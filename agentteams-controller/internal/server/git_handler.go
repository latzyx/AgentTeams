package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitbroker"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskbranch"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxGitJSONBody = 256 << 10

var authRefNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,252}$`)
var teamNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// GitHandler implements Repository registration and the task GitBroker API.
type GitHandler struct {
	task      *TaskHandler
	broker    *gitbroker.Broker
	audit     *audit.Client
	mu        sync.Mutex
	docLocks  map[string]*sync.Mutex
	taskLocks map[string]*sync.Mutex
}

// NewGitHandler constructs the Repository + GitBroker handler.
func NewGitHandler(deps ServerDeps, th *TaskHandler) *GitHandler {
	root := strings.TrimSpace(os.Getenv("AGENTTEAMS_GIT_ROOT"))
	if root == "" {
		root = filepath.Join(os.TempDir(), "agentteams-git")
	}
	return &GitHandler{
		task:      th,
		broker:    gitbroker.New(root),
		audit:     audit.NewClient(deps.OSS),
		docLocks:  map[string]*sync.Mutex{},
		taskLocks: map[string]*sync.Mutex{},
	}
}

func (h *GitHandler) lockIn(m map[string]*sync.Mutex, key string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := m[key]
	if l == nil {
		l = &sync.Mutex{}
		m[key] = l
	}
	return l
}

func (h *GitHandler) withLock(m map[string]*sync.Mutex, key string, fn func() error) error {
	l := h.lockIn(m, key)
	l.Lock()
	defer l.Unlock()
	return fn()
}

func decodeGitJSON(w http.ResponseWriter, r *http.Request, dst any, max int) bool {
	r.Body = http.MaxBytesReader(w, r.Body, int64(max))
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func callerOf(r *http.Request) *authpkg.CallerIdentity {
	return authpkg.CallerFromContext(r.Context())
}

func isAdminCaller(c *authpkg.CallerIdentity) bool {
	return c != nil && (c.Role == authpkg.RoleAdmin || c.Role == authpkg.RoleManager || c.HumanPermissionLevel == 1)
}

func callerTeams(c *authpkg.CallerIdentity) []string {
	if c == nil {
		return nil
	}
	if len(c.Teams) > 0 {
		return c.Teams
	}
	if c.Team != "" {
		return []string{c.Team}
	}
	return nil
}

// ---- Repository CRUD -------------------------------------------------------

type repositoryInput struct {
	Name     string `json:"name,omitempty"`
	Metadata *struct {
		Name string `json:"name"`
	} `json:"metadata,omitempty"`
	Spec v1beta1.RepositorySpec `json:"spec"`
}

func normalizeRepositorySpec(spec *v1beta1.RepositorySpec) error {
	if err := gitbroker.ValidateSource(gitbroker.RepoSource{
		Kind: spec.Source.Kind, URL: spec.Source.URL, Path: spec.Source.Path,
	}); err != nil {
		return err
	}
	if spec.DefaultBranch == "" {
		spec.DefaultBranch = gitbroker.DefaultBaseRef
	}
	if !gitbroker.ValidRef(spec.DefaultBranch) {
		return fmt.Errorf("%w: invalid defaultBranch", gitbroker.ErrInvalidInput)
	}
	if len(spec.ProtectedBranches) == 0 {
		spec.ProtectedBranches = []string{"main", "release/*"}
	}
	for _, p := range spec.ProtectedBranches {
		if p == "" || len(p) > 255 || strings.IndexFunc(p, func(r rune) bool { return r < 32 }) >= 0 {
			return fmt.Errorf("%w: invalid protectedBranches entry", gitbroker.ErrInvalidInput)
		}
	}
	if spec.AuthRef != nil {
		if spec.AuthRef.Kind != "credential" && spec.AuthRef.Kind != "secret" {
			return fmt.Errorf("%w: authRef.kind must be credential or secret", gitbroker.ErrInvalidInput)
		}
		if !authRefNameRe.MatchString(spec.AuthRef.Name) {
			return fmt.Errorf("%w: invalid authRef.name", gitbroker.ErrInvalidInput)
		}
	}
	seen := map[string]bool{}
	for _, t := range spec.AllowedTeams {
		if !teamNameRe.MatchString(t) || seen[t] {
			return fmt.Errorf("%w: invalid or duplicate allowedTeams entry", gitbroker.ErrInvalidInput)
		}
		seen[t] = true
	}
	if spec.Limits.MaxMirrorBytes < 0 || spec.Limits.MaxRepoBytes < 0 || spec.Limits.MaxDiffBytes < 0 {
		return fmt.Errorf("%w: limits must be non-negative", gitbroker.ErrInvalidInput)
	}
	if spec.Sync.LFS {
		return fmt.Errorf("%w: git lfs is not supported in P0", gitbroker.ErrInvalidInput)
	}
	if spec.WorktreeMode != nil && !*spec.WorktreeMode {
		return fmt.Errorf("%w: worktreeMode=false is not supported in P0", gitbroker.ErrInvalidInput)
	}
	return nil
}

func repoConfigFromCR(r *v1beta1.Repository) gitbroker.RepoConfig {
	return gitbroker.RepoConfig{
		Name:              r.Name,
		Source:            gitbroker.RepoSource{Kind: r.Spec.Source.Kind, URL: r.Spec.Source.URL, Path: r.Spec.Source.Path},
		DefaultBranch:     r.Spec.DefaultBranch,
		ProtectedBranches: r.Spec.ProtectedBranches,
		Limits: gitbroker.Limits{
			MaxMirrorBytes: r.Spec.Limits.MaxMirrorBytes,
			MaxRepoBytes:   r.Spec.Limits.MaxRepoBytes,
			MaxDiffBytes:   r.Spec.Limits.MaxDiffBytes,
		},
	}
}

func repositoryVisible(caller *authpkg.CallerIdentity, repo *v1beta1.Repository) bool {
	if isAdminCaller(caller) {
		return true
	}
	if caller == nil || (caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleTeamLeader) {
		return false
	}
	if len(repo.Spec.AllowedTeams) == 0 {
		return false
	}
	for _, t := range repo.Spec.AllowedTeams {
		if caller.TeamMatches(t) {
			return true
		}
	}
	return false
}

func (h *GitHandler) probeRepository(ctx context.Context, repo *v1beta1.Repository) (gitbroker.ProbeResult, error) {
	res, err := h.broker.Probe(ctx, repoConfigFromCR(repo))
	if err != nil {
		return res, err
	}
	repo.Status.Reachable = true
	repo.Status.DefaultBranchHead = res.HeadSHA
	repo.Status.LastFetchAt = res.LastFetchAt
	repo.Status.Message = ""
	if repo.Spec.DefaultBranch == "" && res.DefaultBranch != "" {
		repo.Spec.DefaultBranch = res.DefaultBranch
	}
	return res, nil
}

func (h *GitHandler) recordGitAudit(r *http.Request, action, target, team, detail string) {
	caller := callerOf(r)
	who, role := "", ""
	if caller != nil {
		who, role = caller.Username, caller.Role
	}
	h.audit.Record(r.Context(), audit.Event{Who: who, Role: role, Target: target, TargetTeam: team, Action: action, Detail: detail})
}

// CreateRepository handles POST /api/v1/repositories.
func (h *GitHandler) CreateRepository(w http.ResponseWriter, r *http.Request) {
	if !isAdminCaller(callerOf(r)) {
		writeError(w, http.StatusForbidden, "admin required")
		return
	}
	var in repositoryInput
	if !decodeGitJSON(w, r, &in, maxGitJSONBody) {
		return
	}
	name := in.Name
	if in.Metadata != nil && in.Metadata.Name != "" {
		if name != "" && name != in.Metadata.Name {
			writeError(w, http.StatusBadRequest, "conflicting repository name")
			return
		}
		name = in.Metadata.Name
	}
	if !gitbroker.ValidRepoName(name) {
		writeError(w, http.StatusBadRequest, "invalid repository name")
		return
	}
	if err := normalizeRepositorySpec(&in.Spec); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	repo := &v1beta1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.task.namespace},
		Spec:       in.Spec,
	}
	if _, err := h.probeRepository(ctx, repo); err != nil {
		writeError(w, http.StatusBadRequest, "repository unreachable: "+err.Error())
		return
	}
	if err := h.task.client.Create(ctx, repo); err != nil {
		if apierrors.IsAlreadyExists(err) {
			writeError(w, http.StatusConflict, "repository already exists")
			return
		}
		writeK8sError(w, "create repository", err)
		return
	}
	h.recordGitAudit(r, "git_repo_register", name, "", "source="+repo.Spec.Source.Kind)
	httputil.WriteJSON(w, http.StatusCreated, repo)
}

// ListRepositories handles GET /api/v1/repositories.
func (h *GitHandler) ListRepositories(w http.ResponseWriter, r *http.Request) {
	var list v1beta1.RepositoryList
	if err := h.task.client.List(r.Context(), &list, client.InNamespace(h.task.namespace)); err != nil {
		writeK8sError(w, "list repositories", err)
		return
	}
	caller := callerOf(r)
	items := make([]v1beta1.Repository, 0, len(list.Items))
	for i := range list.Items {
		if repositoryVisible(caller, &list.Items[i]) {
			items = append(items, list.Items[i])
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *GitHandler) getVisibleRepository(w http.ResponseWriter, r *http.Request, name string) (*v1beta1.Repository, bool) {
	if !gitbroker.ValidRepoName(name) {
		writeError(w, http.StatusBadRequest, "invalid repository name")
		return nil, false
	}
	var repo v1beta1.Repository
	if err := h.task.client.Get(r.Context(), client.ObjectKey{Namespace: h.task.namespace, Name: name}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "repository not found")
			return nil, false
		}
		writeK8sError(w, "get repository", err)
		return nil, false
	}
	if !repositoryVisible(callerOf(r), &repo) {
		writeError(w, http.StatusNotFound, "repository not found")
		return nil, false
	}
	return &repo, true
}

// GetRepository handles GET /api/v1/repositories/{name}.
func (h *GitHandler) GetRepository(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.getVisibleRepository(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	httputil.WriteJSON(w, http.StatusOK, repo)
}

// UpdateRepository handles PUT /api/v1/repositories/{name}.
func (h *GitHandler) UpdateRepository(w http.ResponseWriter, r *http.Request) {
	if !isAdminCaller(callerOf(r)) {
		writeError(w, http.StatusForbidden, "admin required")
		return
	}
	name := r.PathValue("name")
	if !gitbroker.ValidRepoName(name) {
		writeError(w, http.StatusBadRequest, "invalid repository name")
		return
	}
	var in repositoryInput
	if !decodeGitJSON(w, r, &in, maxGitJSONBody) {
		return
	}
	if (in.Name != "" && in.Name != name) || (in.Metadata != nil && in.Metadata.Name != "" && in.Metadata.Name != name) {
		writeError(w, http.StatusBadRequest, "repository name is immutable")
		return
	}
	if err := normalizeRepositorySpec(&in.Spec); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	var saved v1beta1.Repository
	for attempt := 0; attempt < 3; attempt++ {
		var cur v1beta1.Repository
		if err := h.task.client.Get(ctx, client.ObjectKey{Namespace: h.task.namespace, Name: name}, &cur); err != nil {
			if apierrors.IsNotFound(err) {
				writeError(w, http.StatusNotFound, "repository not found")
				return
			}
			writeK8sError(w, "get repository", err)
			return
		}
		cur.Spec = in.Spec
		if _, err := h.probeRepository(ctx, &cur); err != nil {
			writeError(w, http.StatusBadRequest, "repository unreachable: "+err.Error())
			return
		}
		if err := h.task.client.Update(ctx, &cur); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			writeK8sError(w, "update repository", err)
			return
		}
		saved = cur
		break
	}
	if saved.Name == "" {
		writeError(w, http.StatusConflict, "repository update conflict")
		return
	}
	h.recordGitAudit(r, "git_repo_update", name, "", "source="+saved.Spec.Source.Kind)
	httputil.WriteJSON(w, http.StatusOK, saved)
}

// DeleteRepository handles DELETE /api/v1/repositories/{name}.
func (h *GitHandler) DeleteRepository(w http.ResponseWriter, r *http.Request) {
	if !isAdminCaller(callerOf(r)) {
		writeError(w, http.StatusForbidden, "admin required")
		return
	}
	name := r.PathValue("name")
	if !gitbroker.ValidRepoName(name) {
		writeError(w, http.StatusBadRequest, "invalid repository name")
		return
	}
	var repo v1beta1.Repository
	if err := h.task.client.Get(r.Context(), client.ObjectKey{Namespace: h.task.namespace, Name: name}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "repository not found")
			return
		}
		writeK8sError(w, "get repository", err)
		return
	}
	if err := h.task.client.Delete(r.Context(), &repo); err != nil && !apierrors.IsNotFound(err) {
		writeK8sError(w, "delete repository", err)
		return
	}
	h.recordGitAudit(r, "git_repo_delete", name, "", "source="+repo.Spec.Source.Kind)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
}

// ---- task execution authorization -----------------------------------------

type gitTaskContext struct {
	key    string
	team   string
	main   string
	worker string
	taskID string
	task   map[string]any
}

// activeExecution mirrors ReportTaskBranch's admission checks for the
// calling Worker's own active execution.
func (h *GitHandler) activeExecution(w http.ResponseWriter, r *http.Request, id string) (*gitTaskContext, bool) {
	if !isSafeTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task")
		return nil, false
	}
	key, team, ok := h.task.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return nil, false
	}
	if team == "" || team != candidateTeam(key) {
		writeError(w, http.StatusForbidden, "team task required")
		return nil, false
	}
	ctx := r.Context()
	body, err := h.task.oss.GetObject(ctx, key)
	var task map[string]any
	var raw map[string]json.RawMessage
	if err != nil || json.Unmarshal(body, &task) != nil || json.Unmarshal(body, &raw) != nil {
		writeError(w, http.StatusServiceUnavailable, "task unavailable")
		return nil, false
	}
	main := coordinationString(task, "main_task_id")
	if !isSafeTaskID(main) || main == id || task["task_id"] != id || task["status"] != "in_progress" || task["task_kind"] == "main" {
		writeError(w, http.StatusConflict, "active plan execution required")
		return nil, false
	}
	if !h.task.taskExecutionAdmission(w, r, key, task) {
		return nil, false
	}
	if _, ok := h.task.ownedTaskExecution(w, r, raw, false); !ok {
		return nil, false
	}
	if stale, e := h.task.taskExecutionSuperseded(ctx, key, raw); e != nil || stale {
		writeError(w, http.StatusConflict, "execution no longer current")
		return nil, false
	}
	worker := coordinationString(task, "assigned_to")
	parent, e := h.task.oss.GetObject(ctx, path.Join(path.Dir(path.Dir(key)), main, "meta.json"))
	var plan struct {
		ID     string          `json:"task_id"`
		Kind   string          `json:"task_kind"`
		Status string          `json:"status"`
		Tasks  []taskIndexNode `json:"tasks"`
	}
	if e != nil || json.Unmarshal(parent, &plan) != nil || plan.ID != main || plan.Kind != "main" || (plan.Status != "in_progress" && plan.Status != "assigned") {
		writeError(w, http.StatusConflict, "inactive main task")
		return nil, false
	}
	matched := false
	for _, node := range plan.Tasks {
		if node.TaskID == id && node.AssignedTo == worker {
			matched = true
		}
	}
	if !matched {
		writeError(w, http.StatusConflict, "assignment changed")
		return nil, false
	}
	return &gitTaskContext{key: key, team: team, main: main, worker: worker, taskID: id, task: task}, true
}

// taskAccess resolves read access for status/diff commands.
func (h *GitHandler) taskAccess(w http.ResponseWriter, r *http.Request, id string) (key, team, main string, ok bool) {
	if !isSafeTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task")
		return "", "", "", false
	}
	key, team, ok = h.task.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return "", "", "", false
	}
	if team == "" {
		writeError(w, http.StatusForbidden, "team task required")
		return "", "", "", false
	}
	body, err := h.task.oss.GetObject(r.Context(), key)
	var task map[string]any
	if err != nil || json.Unmarshal(body, &task) != nil {
		writeError(w, http.StatusServiceUnavailable, "task unavailable")
		return "", "", "", false
	}
	main = coordinationString(task, "main_task_id")
	if main == "" {
		main = id
	}
	if !isSafeTaskID(main) {
		writeError(w, http.StatusConflict, "invalid main task identity")
		return "", "", "", false
	}
	return key, team, main, true
}

// ---- authoritative development document -----------------------------------

func devDocPath(team, main string) string {
	return path.Join("teams", team, "shared/development", main+".json")
}

// readDevDoc reads and normalizes a development document. Missing documents
// yield an empty v2 document.
func (h *GitHandler) readDevDoc(ctx context.Context, dst, main string) (*gitbroker.DevDoc, bool, error) {
	data, err := h.task.oss.GetObject(ctx, dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &gitbroker.DevDoc{Version: 2, TaskID: main, Repositories: []gitbroker.RepoRecord{}}, true, nil
		}
		return nil, false, err
	}
	doc, err := gitbroker.ParseDevDoc(data, main)
	if err != nil {
		return nil, false, err
	}
	return doc, false, nil
}

// mutateDevDoc applies fn under a per-document lock with optimistic ETag
// concurrency (3 attempts) and returns the persisted document.
func (h *GitHandler) mutateDevDoc(ctx context.Context, dst, main string, fn func(*gitbroker.DevDoc) error) (*gitbroker.DevDoc, error) {
	var out *gitbroker.DevDoc
	err := h.withLock(h.docLocks, dst, func() error {
		for attempt := 0; attempt < 3; attempt++ {
			data, err := h.task.oss.GetObject(ctx, dst)
			create := errors.Is(err, os.ErrNotExist)
			if err != nil && !create {
				return err
			}
			doc := &gitbroker.DevDoc{Version: 2, TaskID: main, Repositories: []gitbroker.RepoRecord{}}
			if !create {
				parsed, perr := gitbroker.ParseDevDoc(data, main)
				if perr != nil {
					return perr
				}
				doc = parsed
			}
			if err := fn(doc); err != nil {
				return err
			}
			next, err := doc.Marshal()
			if err != nil {
				return err
			}
			if len(next) > taskbranch.MaxBytes {
				return fmt.Errorf("%w: development document too large", gitbroker.ErrLimitExceeded)
			}
			if create {
				err = h.task.oss.PutObjectIfAbsent(ctx, dst, next)
			} else if cw, ok := h.task.oss.(conditionalWriter); ok {
				err = cw.PutObjectIfMatchStrict(ctx, dst, next, contentETag(data))
			} else {
				return fmt.Errorf("%w: conditional update unavailable", gitbroker.ErrConflict)
			}
			if err != nil {
				continue
			}
			saved, gerr := h.task.oss.GetObject(ctx, dst)
			if gerr != nil || !bytes.Equal(saved, next) {
				continue
			}
			out = doc
			return nil
		}
		return fmt.Errorf("%w: development record update failed; refresh and retry", gitbroker.ErrConflict)
	})
	return out, err
}

func writeGitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, gitbroker.ErrProtectedBranch), errors.Is(err, gitbroker.ErrBranchMismatch):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, gitbroker.ErrPathEscape), errors.Is(err, gitbroker.ErrForbiddenPath):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, gitbroker.ErrSubmodule):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, gitbroker.ErrNothingToCommit):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, gitbroker.ErrLimitExceeded):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, gitbroker.ErrNotPrepared), errors.Is(err, gitbroker.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, gitbroker.ErrInvalidInput), errors.Is(err, gitbroker.ErrUnsupportedSource):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "git operation failed")
	}
}

func repositoryAllowedForTeam(repo *v1beta1.Repository, team string) bool {
	if len(repo.Spec.AllowedTeams) == 0 {
		return true
	}
	for _, t := range repo.Spec.AllowedTeams {
		if t == team {
			return true
		}
	}
	return false
}

// ---- prepare / status / diff / commit -------------------------------------

type gitPrepareRequest struct {
	Repo        string `json:"repo"`
	ExecutionID string `json:"executionId,omitempty"`
	BaseRef     string `json:"baseRef,omitempty"`
}

// PrepareTaskGit handles POST /api/v1/tasks/{id}/git/prepare.
func (h *GitHandler) PrepareTaskGit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in gitPrepareRequest
	if !decodeGitJSON(w, r, &in, maxGitJSONBody) {
		return
	}
	if !gitbroker.ValidRepoName(in.Repo) {
		writeError(w, http.StatusBadRequest, "invalid repo")
		return
	}
	if in.ExecutionID != "" && in.ExecutionID != id {
		writeError(w, http.StatusBadRequest, "executionId must match task id")
		return
	}
	execID := id
	tctx, ok := h.activeExecution(w, r, id)
	if !ok {
		return
	}
	if !ValidTaskBranchSafe(tctx.team, tctx.main, execID) {
		writeError(w, http.StatusBadRequest, "invalid branch namespace")
		return
	}
	branch, err := gitbroker.TaskBranch(tctx.team, tctx.main, execID)
	if err != nil {
		writeGitError(w, err)
		return
	}
	ctx := r.Context()
	var repo v1beta1.Repository
	if err := h.task.client.Get(ctx, client.ObjectKey{Namespace: h.task.namespace, Name: in.Repo}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "repository not found")
			return
		}
		writeK8sError(w, "get repository", err)
		return
	}
	if !repositoryAllowedForTeam(&repo, tctx.team) {
		h.recordGitAudit(r, "git_repo_denied", in.Repo, tctx.team, "task="+tctx.main+" execution="+execID)
		writeError(w, http.StatusForbidden, "repository not allowed for team")
		return
	}
	wt, err := h.broker.WorktreePath(tctx.main, execID, in.Repo)
	if err != nil {
		writeGitError(w, err)
		return
	}
	dst := devDocPath(tctx.team, tctx.main)
	var result map[string]any
	err = h.withLock(h.taskLocks, dst+"/"+execID, func() error {
		doc, _, derr := h.readDevDoc(ctx, dst, tctx.main)
		if derr != nil {
			return derr
		}
		if rrec, erec := doc.FindExecution(in.Repo, execID); erec != nil {
			if erec.Branch != branch {
				return fmt.Errorf("%w: execution branch changed", gitbroker.ErrConflict)
			}
			// Re-create the worktree from the recorded base if it was lost.
			mirror, merr := h.broker.EnsureMirror(ctx, repoConfigFromCR(&repo))
			if merr != nil {
				return merr
			}
			head, perr := h.broker.Prepare(ctx, gitbroker.PrepareRequest{
				MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: erec.BaseSHA,
				Protected: repo.Spec.ProtectedBranches,
			})
			if perr != nil {
				return perr
			}
			result = map[string]any{
				"taskId": tctx.main, "executionId": execID, "worker": tctx.worker, "repo": in.Repo,
				"branch": branch, "baseRef": rrec.Base.Ref, "baseSha": erec.BaseSHA, "headSha": head,
				"worktree": wt, "state": erec.State,
			}
			return nil
		}
		cfg := repoConfigFromCR(&repo)
		mirror, err := h.broker.EnsureMirror(ctx, cfg)
		if err != nil {
			return err
		}
		baseRef := strings.TrimSpace(in.BaseRef)
		if baseRef == "" {
			baseRef = repo.Spec.DefaultBranch
		}
		if baseRef == "" {
			baseRef = mirror.DefaultBranch
		}
		if baseRef == "" {
			baseRef = gitbroker.DefaultBaseRef
		}
		baseSHA, err := h.broker.ResolveBase(ctx, mirror.MirrorDir, baseRef)
		if err != nil {
			return err
		}
		head, err := h.broker.Prepare(ctx, gitbroker.PrepareRequest{
			MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: baseSHA,
			Protected: repo.Spec.ProtectedBranches,
		})
		if err != nil {
			return err
		}
		rec := gitbroker.ExecutionRecord{
			ExecutionID: execID, Worker: tctx.worker, Branch: branch, BaseSHA: baseSHA, HeadSHA: head,
			State: "prepared", UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		if _, err := h.mutateDevDoc(ctx, dst, tctx.main, func(d *gitbroker.DevDoc) error {
			if _, existing := d.FindExecution(in.Repo, execID); existing != nil {
				return nil
			}
			d.UpsertExecution(in.Repo, repo.Spec.Source.Kind, gitbroker.BaseRef{Ref: baseRef, SHA: baseSHA}, rec)
			return nil
		}); err != nil {
			return err
		}
		result = map[string]any{
			"taskId": tctx.main, "executionId": execID, "worker": tctx.worker, "repo": in.Repo,
			"branch": branch, "baseRef": baseRef, "baseSha": baseSHA, "headSha": head,
			"worktree": wt, "state": "prepared",
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, gitbroker.ErrProtectedBranch) {
			h.recordGitAudit(r, "git_protected_branch_denied", in.Repo, tctx.team, "task="+tctx.main+" execution="+execID+" action=prepare")
		}
		writeGitError(w, err)
		return
	}
	h.recordGitAudit(r, "git_prepare", in.Repo, tctx.team, fmt.Sprintf("task=%s execution=%s branch=%s base=%s", tctx.main, execID, branch, fmt.Sprint(result["baseSha"])))
	httputil.WriteJSON(w, http.StatusOK, result)
}

// ValidTaskBranchSafe checks branch namespace segments without importing a
// second validator surface.
func ValidTaskBranchSafe(team, main, exec string) bool {
	_, err := gitbroker.TaskBranch(team, main, exec)
	return err == nil
}

type gitLiveObservation struct {
	Repo        string                 `json:"repo"`
	ExecutionID string                 `json:"executionId"`
	Worktree    string                 `json:"worktree,omitempty"`
	Observation *gitbroker.Observation `json:"observation,omitempty"`
	Error       string                 `json:"error,omitempty"`
}

// GetTaskGitStatus handles GET /api/v1/tasks/{id}/git/status.
func (h *GitHandler) GetTaskGitStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, team, main, ok := h.taskAccess(w, r, id)
	if !ok {
		return
	}
	ctx := r.Context()
	dst := devDocPath(team, main)
	doc, _, err := h.readDevDoc(ctx, dst, main)
	if err != nil {
		writeGitError(w, err)
		return
	}
	repoFilter := r.URL.Query().Get("repo")
	execFilter := r.URL.Query().Get("executionId")
	live := []gitLiveObservation{}
	for _, rr := range doc.Repositories {
		if repoFilter != "" && rr.Repo != repoFilter {
			continue
		}
		for _, er := range rr.Executions {
			if execFilter != "" && er.ExecutionID != execFilter {
				continue
			}
			wt, werr := h.broker.WorktreePath(main, er.ExecutionID, rr.Repo)
			lo := gitLiveObservation{Repo: rr.Repo, ExecutionID: er.ExecutionID, Worktree: wt}
			if werr != nil {
				lo.Error = "invalid worktree identity"
			} else {
				obs, oerr := h.broker.Observe(ctx, wt, er.BaseSHA)
				if oerr != nil {
					lo.Error = oerr.Error()
				} else {
					lo.Observation = &obs
				}
			}
			live = append(live, lo)
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"taskId": main, "version": 2, "repositories": doc.Repositories,
		"observations": doc.Observations, "live": live,
	})
}

// GetTaskGitDiff handles GET /api/v1/tasks/{id}/git/diff.
func (h *GitHandler) GetTaskGitDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, team, main, ok := h.taskAccess(w, r, id)
	if !ok {
		return
	}
	ctx := r.Context()
	doc, _, err := h.readDevDoc(ctx, devDocPath(team, main), main)
	if err != nil {
		writeGitError(w, err)
		return
	}
	repoFilter := r.URL.Query().Get("repo")
	execFilter := r.URL.Query().Get("executionId")
	rrec, erec := doc.FindExecution(repoFilter, execFilter)
	if erec == nil || rrec == nil {
		writeError(w, http.StatusNotFound, "execution not prepared")
		return
	}
	wt, err := h.broker.WorktreePath(main, erec.ExecutionID, rrec.Repo)
	if err != nil {
		writeGitError(w, err)
		return
	}
	maxBytes := int(gitbroker.MaxDiffDefault)
	var repo v1beta1.Repository
	if err := h.task.client.Get(ctx, client.ObjectKey{Namespace: h.task.namespace, Name: rrec.Repo}, &repo); err == nil && repo.Spec.Limits.MaxDiffBytes > 0 {
		maxBytes = int(repo.Spec.Limits.MaxDiffBytes)
	}
	diff, err := h.broker.Diff(ctx, wt, erec.BaseSHA, maxBytes)
	if err != nil {
		writeGitError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"taskId": main, "repo": rrec.Repo, "executionId": erec.ExecutionID, "branch": erec.Branch,
		"baseSha": diff.BaseSHA, "headSha": diff.HeadSHA, "files": diff.Files,
		"diff": diff.Diff, "truncated": diff.Truncated,
	})
}

type gitCommitRequest struct {
	Repo        string   `json:"repo"`
	ExecutionID string   `json:"executionId,omitempty"`
	Message     string   `json:"message"`
	Paths       []string `json:"paths,omitempty"`
}

// CommitTaskGit handles POST /api/v1/tasks/{id}/git/commit.
func (h *GitHandler) CommitTaskGit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in gitCommitRequest
	if !decodeGitJSON(w, r, &in, maxGitJSONBody) {
		return
	}
	if !gitbroker.ValidRepoName(in.Repo) {
		writeError(w, http.StatusBadRequest, "invalid repo")
		return
	}
	if in.ExecutionID != "" && in.ExecutionID != id {
		writeError(w, http.StatusBadRequest, "executionId must match task id")
		return
	}
	if !gitbroker.ValidMessage(in.Message) {
		writeError(w, http.StatusBadRequest, "invalid commit message")
		return
	}
	if len(in.Paths) > gitbroker.MaxPaths {
		writeError(w, http.StatusBadRequest, "too many paths")
		return
	}
	for _, p := range in.Paths {
		if !gitbroker.ValidRelPath(p) || p == ".gitmodules" || strings.HasSuffix(p, "/.gitmodules") {
			h.recordGitAudit(r, "git_path_denied", in.Repo, "", "task="+id+" path_attempted=true")
			writeError(w, http.StatusForbidden, "forbidden path: "+p)
			return
		}
	}
	tctx, ok := h.activeExecution(w, r, id)
	if !ok {
		return
	}
	execID := id
	ctx := r.Context()
	var repo v1beta1.Repository
	if err := h.task.client.Get(ctx, client.ObjectKey{Namespace: h.task.namespace, Name: in.Repo}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "repository not found")
			return
		}
		writeK8sError(w, "get repository", err)
		return
	}
	if !repositoryAllowedForTeam(&repo, tctx.team) {
		h.recordGitAudit(r, "git_repo_denied", in.Repo, tctx.team, "task="+tctx.main+" execution="+execID+" action=commit")
		writeError(w, http.StatusForbidden, "repository not allowed for team")
		return
	}
	dst := devDocPath(tctx.team, tctx.main)
	var result map[string]any
	err := h.withLock(h.taskLocks, dst+"/"+execID, func() error {
		doc, _, derr := h.readDevDoc(ctx, dst, tctx.main)
		if derr != nil {
			return derr
		}
		rrec, erec := doc.FindExecution(in.Repo, execID)
		if rrec == nil || erec == nil {
			return fmt.Errorf("%w: execution not prepared", gitbroker.ErrNotPrepared)
		}
		if erec.Branch == "" || !gitbroker.ValidTaskBranch(erec.Branch) {
			return fmt.Errorf("%w: recorded branch invalid", gitbroker.ErrBranchMismatch)
		}
		wt, werr := h.broker.WorktreePath(tctx.main, execID, in.Repo)
		if werr != nil {
			return werr
		}
		commit, cerr := h.broker.Commit(ctx, wt, erec.Branch, in.Message, in.Paths, repo.Spec.ProtectedBranches)
		if cerr != nil {
			return cerr
		}
		obs, _ := h.broker.Observe(ctx, wt, erec.BaseSHA)
		if _, merr := h.mutateDevDoc(ctx, dst, tctx.main, func(d *gitbroker.DevDoc) error {
			_, pe := d.FindExecution(in.Repo, execID)
			if pe == nil {
				return fmt.Errorf("%w: execution record disappeared", gitbroker.ErrConflict)
			}
			for _, c := range pe.Commits {
				if c.SHA == commit.SHA {
					pe.HeadSHA = commit.SHA
					pe.Dirty = obs.Dirty
					pe.State = "committed"
					pe.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
					return nil
				}
			}
			pe.Commits = append(pe.Commits, commit)
			pe.HeadSHA = commit.SHA
			pe.Dirty = obs.Dirty
			pe.State = "committed"
			pe.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			return nil
		}); merr != nil {
			return merr
		}
		result = map[string]any{
			"taskId": tctx.main, "executionId": execID, "repo": in.Repo, "branch": erec.Branch,
			"commit": commit, "headSha": commit.SHA, "dirty": obs.Dirty, "state": "committed",
		}
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, gitbroker.ErrProtectedBranch), errors.Is(err, gitbroker.ErrBranchMismatch):
			h.recordGitAudit(r, "git_protected_branch_denied", in.Repo, tctx.team, fmt.Sprintf("task=%s execution=%s action=commit", tctx.main, execID))
		case errors.Is(err, gitbroker.ErrPathEscape), errors.Is(err, gitbroker.ErrForbiddenPath), errors.Is(err, gitbroker.ErrSubmodule):
			h.recordGitAudit(r, "git_path_denied", in.Repo, tctx.team, fmt.Sprintf("task=%s execution=%s action=commit", tctx.main, execID))
		}
		writeGitError(w, err)
		return
	}
	h.recordGitAudit(r, "git_commit", in.Repo, tctx.team, fmt.Sprintf("task=%s execution=%s branch=%s sha=%s", tctx.main, execID, result["branch"], result["headSha"]))
	httputil.WriteJSON(w, http.StatusOK, result)
}
