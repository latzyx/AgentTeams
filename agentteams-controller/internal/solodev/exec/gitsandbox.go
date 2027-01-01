package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"crypto/rand"
	"encoding/hex"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitbroker"
)

// GitSandbox is the git-backed execution layer: every project binds to its
// own repository mirror (gitbroker), every requirement executes in an
// isolated worktree on branch agentteams/solodev/<project>/<reqId>, and
// delivery commits the session's changes and merges the branch back into
// the base branch (ff-only first, then an explicit merge commit; conflicts
// surface as ErrMergeConflict for the loop's needs_human path).
//
// The P1 run environment is the worktree itself; a container-backed sandbox
// is a future implementation behind the same Layer interface. Sessions are
// stateless: the session id IS the branch, so persisted requirement records
// survive controller restarts.
type GitSandbox struct {
	broker *gitbroker.Broker
	root   string

	mu       sync.Mutex
	bindings map[string]Binding

	// harness is the optional adapter slot (§12.5): when attached and
	// enabled, Open starts the harness runtime inside the session worktree
	// and the layer implements RequirementRunner, replacing the built-in
	// deterministic development step. The git layer keeps owning branches
	// and merge-back either way.
	harness         HarnessAdapter
	harnessEnabled  bool
	harnessHandles  map[string]RuntimeHandle // branch → runtime handle
	harnessGen      map[string]int64         // branch → recovery generation
}

func NewGitSandbox(root string) *GitSandbox {
	return &GitSandbox{
		broker:         gitbroker.New(root),
		root:           root,
		bindings:       map[string]Binding{},
		harnessHandles: map[string]RuntimeHandle{},
		harnessGen:     map[string]int64{},
	}
}

// SetHarness attaches (or replaces) the harness adapter for this layer.
// enabled=false detaches it: the layer falls back to the built-in
// deterministic executor ("builtin" runtime).
func (g *GitSandbox) SetHarness(adapter HarnessAdapter, enabled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.harness = adapter
	g.harnessEnabled = enabled && adapter != nil
	if !g.harnessEnabled {
		g.harnessHandles = map[string]RuntimeHandle{}
		g.harnessGen = map[string]int64{}
	}
}

// harnessMode reports whether sessions open with a harness runtime.
func (g *GitSandbox) harnessMode() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.harnessEnabled
}

// newProcessID generates a fresh AGENTTEAMS_PROCESS_ID per runtime start
// (a restart always re-registers with a new identity per the recovery
// boundaries).
func newProcessID() string {
	return "solodev-" + strings.ReplaceAll(time.Now().UTC().Format("20060102T150405.000000000"), ".", "") + "-" + strings.ToLower(shaHex())
}

func shaHex() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (g *GitSandbox) Name() string  { return NameGitSandbox }
func (g *GitSandbox) Enabled() bool { return true }

// repoName is the per-project mirror name inside the broker root.
func repoName(project string) string { return "solodev-" + project }

// BranchOf builds the canonical requirement branch:
// agentteams/solodev/<project>/<reqId> (gitbroker's 3-segment convention
// with "solodev" as the team segment).
func BranchOf(project, requirementID string) (string, error) {
	return gitbroker.TaskBranch("solodev", project, requirementID)
}

func validProjectSegment(project string) bool {
	return gitbroker.ValidTaskSegment(project) && !strings.ContainsAny(project, "./\\")
}

func (g *GitSandbox) BindProject(ctx context.Context, b Binding) error {
	if !validProjectSegment(b.Project) {
		return fmt.Errorf("%w: project %q", gitbroker.ErrInvalidInput, b.Project)
	}
	if b.Source.Kind == "" {
		return fmt.Errorf("%w: repository source kind is required", gitbroker.ErrInvalidInput)
	}
	base := b.BaseBranch
	if base == "" {
		base = gitbroker.DefaultBaseRef
	}
	cfg := gitbroker.RepoConfig{
		Name:              repoName(b.Project),
		Source:            b.Source,
		DefaultBranch:     base,
		ProtectedBranches: b.Protected,
	}
	if _, err := g.broker.EnsureMirror(ctx, cfg); err != nil {
		return err
	}
	// The mirror clone is created with the mirror refspec
	// (+refs/*:refs/*), whose fetches would force-update local branches
	// and wipe delivered work. Repoint it at remote-tracking refs so
	// later fetches only refresh refs/remotes/origin/* and the local
	// base/task branches stay owned by the execution layer.
	if _, err := gitRun(ctx, g.broker.MirrorPath(repoName(b.Project)),
		"config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return fmt.Errorf("reconfigure mirror refspec: %w", err)
	}
	g.mu.Lock()
	g.bindings[b.Project] = b
	g.mu.Unlock()
	return nil
}

func (g *GitSandbox) BindingOf(project string) (Binding, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, ok := g.bindings[project]
	return b, ok
}

func (g *GitSandbox) bindingFor(ctx context.Context, project, baseBranch string) (Binding, string, error) {
	b, ok := g.BindingOf(project)
	if !ok {
		return Binding{}, "", ErrNotBound
	}
	// Refresh the mirror so the base branch reflects the source repository.
	if _, err := g.broker.EnsureMirror(ctx, gitbroker.RepoConfig{
		Name:              repoName(project),
		Source:            b.Source,
		DefaultBranch:     b.BaseBranch,
		ProtectedBranches: b.Protected,
	}); err != nil {
		return Binding{}, "", err
	}
	if baseBranch == "" {
		baseBranch = b.BaseBranch
	}
	return b, baseBranch, nil
}

// Open resolves the session's branch and worktree. Idempotent: an existing
// worktree/branch is reused (gitbroker.Prepare semantics).
func (g *GitSandbox) Open(ctx context.Context, job Job) (Session, error) {
	if !validProjectSegment(job.Project) {
		return Session{}, fmt.Errorf("%w: project %q", gitbroker.ErrInvalidInput, job.Project)
	}
	binding, base, err := g.bindingFor(ctx, job.Project, job.BaseBranch)
	if err != nil {
		return Session{}, err
	}
	branch, err := BranchOf(job.Project, job.RequirementID)
	if err != nil {
		return Session{}, err
	}
	mirror := g.broker.MirrorPath(repoName(job.Project))
	baseSHA, err := g.broker.ResolveBase(ctx, mirror, base)
	if err != nil {
		return Session{}, err
	}
	worktree, err := g.broker.WorktreePath(job.Project, job.RequirementID, repoName(job.Project))
	if err != nil {
		return Session{}, err
	}
	head, err := g.broker.Prepare(ctx, gitbroker.PrepareRequest{
		MirrorDir: mirror,
		Worktree:  worktree,
		Branch:    branch,
		BaseSHA:   baseSHA,
		Protected: binding.Protected,
	})
	if err != nil {
		return Session{}, err
	}
	session := Session{ID: branch, Branch: branch, BaseSHA: baseSHA, Head: head, Sandbox: "worktree"}

	// Harness mode: start the runtime inside the session worktree
	// (§12.5). The git contract above is untouched; the adapter owns the
	// native launch per the harness admission standard.
	if g.harnessMode() {
		g.mu.Lock()
		adapter := g.harness
		g.mu.Unlock()
		spec := StartSpec{
			Runtime:     adapter.RuntimeName(),
			Role:        "worker",
			Team:        job.Project,
			Workspace:   worktree,
			ProcessID:   newProcessID(),
			ControllerURL: job.ControllerURL,
			TokenFile:   job.TokenFile,
		}
		handle, herr := adapter.StartRuntime(ctx, spec)
		if herr != nil {
			return Session{}, fmt.Errorf("harness runtime start: %w", herr)
		}
		g.mu.Lock()
		g.harnessHandles[branch] = handle
		if _, ok := g.harnessGen[branch]; !ok {
			g.harnessGen[branch] = 1
		}
		g.mu.Unlock()
		session.Sandbox = "harness:" + handle.Runtime
		session.ProcessID = handle.ProcessID
		session.Generation = g.harnessGen[branch]
	}
	return session, nil
}

func (g *GitSandbox) Observe(ctx context.Context, sessionID string) (Observation, error) {
	session, err := g.resolve(sessionID)
	if err != nil {
		return Observation{}, err
	}
	if _, err := os.Stat(session.worktree); err != nil {
		return Observation{}, fmt.Errorf("%w: worktree %s", ErrSessionUnknown, sessionID)
	}
	obs, err := g.broker.Observe(ctx, session.worktree, session.baseSHA)
	if err != nil {
		return Observation{}, err
	}
	files := make([]FileStat, 0, len(obs.Files)+8)
	files = append(files, obs.Files...)
	if obs.Dirty {
		// Committed stats alone hide the in-progress work; augment with
		// the uncommitted paths so the dashboard sees what the loop is
		// writing right now.
		if out, serr := gitRun(ctx, session.worktree, "status", "--porcelain", "-z", "--untracked-files=all"); serr == nil {
			for _, rec := range strings.Split(string(out), "\x00") {
				if len(rec) < 4 {
					continue
				}
				files = append(files, FileStat{Path: strings.TrimSpace(rec[3:])})
			}
		}
	}
	return Observation{Branch: obs.Branch, Head: obs.HeadSHA, Dirty: obs.Dirty, Files: files}, nil
}

type resolvedSession struct {
	project, requirementID, branch, baseBranch, baseSHA, worktree string
}

// resolve parses the session id (the branch name) into its paths — the
// layer keeps no session state, so restarts and dashboard reads work from
// the persisted requirement record alone.
func (g *GitSandbox) resolve(sessionID string) (resolvedSession, error) {
	rest, ok := strings.CutPrefix(sessionID, gitbroker.BranchPrefix)
	if !ok || !gitbroker.ValidTaskBranch(sessionID) {
		return resolvedSession{}, fmt.Errorf("%w: %s", ErrSessionUnknown, sessionID)
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] != "solodev" {
		return resolvedSession{}, fmt.Errorf("%w: %s", ErrSessionUnknown, sessionID)
	}
	project, requirementID := parts[1], parts[2]
	if !validProjectSegment(project) {
		return resolvedSession{}, fmt.Errorf("%w: project %q", gitbroker.ErrInvalidInput, project)
	}
	worktree, err := g.broker.WorktreePath(project, requirementID, repoName(project))
	if err != nil {
		return resolvedSession{}, err
	}
	return resolvedSession{
		project:       project,
		requirementID: requirementID,
		branch:        sessionID,
		baseBranch:    "",
		worktree:      worktree,
	}, nil
}

func (g *GitSandbox) WriteFile(_ context.Context, sessionID, relPath, content string) error {
	session, err := g.resolve(sessionID)
	if err != nil {
		return err
	}
	if !gitbroker.ValidRelPath(relPath) {
		return fmt.Errorf("%w: %q", gitbroker.ErrForbiddenPath, relPath)
	}
	if _, err := os.Stat(session.worktree); err != nil {
		return fmt.Errorf("%w: worktree %s", ErrSessionUnknown, sessionID)
	}
	target := filepath.Join(session.worktree, filepath.FromSlash(relPath))
	if !inside(session.worktree, target) {
		return fmt.Errorf("%w: %q", gitbroker.ErrPathEscape, relPath)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, []byte(content), 0o644)
}

func (g *GitSandbox) ReadFile(_ context.Context, sessionID, relPath string) (string, error) {
	session, err := g.resolve(sessionID)
	if err != nil {
		return "", err
	}
	if !gitbroker.ValidRelPath(relPath) {
		return "", fmt.Errorf("%w: %q", gitbroker.ErrForbiddenPath, relPath)
	}
	target := filepath.Join(session.worktree, filepath.FromSlash(relPath))
	if !inside(session.worktree, target) {
		return "", fmt.Errorf("%w: %q", gitbroker.ErrPathEscape, relPath)
	}
	raw, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (g *GitSandbox) Deliver(ctx context.Context, sessionID string, o DeliverOptions) (DeliverResult, error) {
	session, err := g.resolve(sessionID)
	if err != nil {
		return DeliverResult{}, err
	}
	if _, err := os.Stat(session.worktree); err != nil {
		return DeliverResult{}, fmt.Errorf("%w: worktree %s", ErrSessionUnknown, sessionID)
	}
	binding, base, err := g.bindingFor(ctx, session.project, session.baseBranch)
	if err != nil {
		return DeliverResult{}, err
	}
	session.baseBranch = base

	message := strings.TrimSpace(o.Message)
	if message == "" {
		message = "solo-dev: deliver " + session.requirementID
	}
	// Empty paths let the broker commit every change in the worktree;
	// ErrNothingToCommit still proceeds to the (possibly no-op) merge.
	_, err = g.broker.Commit(ctx, session.worktree, session.branch, message, nil, binding.Protected)
	if err != nil && !errors.Is(err, gitbroker.ErrNothingToCommit) {
		return DeliverResult{}, err
	}

	mergeCommit, err := g.mergeIntoBase(ctx, session, base, message)
	if err != nil {
		return DeliverResult{}, err
	}
	// The session worktree is cleaned up; the branch stays for inspection.
	if err := g.removeWorktree(ctx, session.project, session.worktree); err != nil {
		return DeliverResult{}, err
	}
	return DeliverResult{Branch: session.branch, MergedInto: base, MergeCommit: mergeCommit}, nil
}

// mergeIntoBase merges the requirement branch back into the base branch.
// It uses a detached-HEAD scratch worktree of the mirror and publishes the
// merged head with update-ref, then removes the scratch worktree — the
// base branch is never left checked out, so mirror fetches keep working
// between deliveries. ff-only first; an explicit merge commit as fallback;
// any conflict aborts and surfaces ErrMergeConflict — never a forced push
// (guardrail: no silent overwrite).
func (g *GitSandbox) mergeIntoBase(ctx context.Context, session resolvedSession, base, message string) (string, error) {
	mirror := g.broker.MirrorPath(repoName(session.project))
	baseDir := filepath.Join(g.root, "base", session.project)
	_, _ = gitRun(ctx, mirror, "worktree", "remove", "--force", baseDir)
	_, _ = gitRun(ctx, mirror, "worktree", "prune")
	// Opportunistic fast-forward of the base branch to its source state:
	// when the source advanced and the local base never diverged, follow
	// it; otherwise keep the local base and let the merge surface any
	// conflict as needs_human.
	originBase := "refs/remotes/origin/" + base
	if out, err := gitRun(ctx, mirror, "rev-parse", "--verify", originBase); err == nil {
		if _, err := gitRun(ctx, mirror, "merge-base", "--is-ancestor", "refs/heads/"+base, originBase); err == nil {
			_, _ = gitRun(ctx, mirror, "update-ref", "refs/heads/"+base, strings.TrimSpace(string(out)))
		}
	}
	baseSHA, err := g.broker.ResolveBase(ctx, mirror, base)
	if err != nil {
		return "", err
	}
	if _, err := gitRun(ctx, mirror, "worktree", "add", "--detach", baseDir, baseSHA); err != nil {
		return "", fmt.Errorf("prepare base worktree: %w", err)
	}
	defer func() {
		_, _ = gitRun(ctx, mirror, "worktree", "remove", "--force", baseDir)
		_, _ = gitRun(ctx, mirror, "worktree", "prune")
	}()
	if _, err := gitRun(ctx, baseDir, "merge", "--ff-only", session.branch); err != nil {
		// Base moved or diverged: try an explicit merge commit.
		if _, merr := gitRun(ctx, baseDir, "merge", "--no-ff", "-m", message, session.branch); merr != nil {
			_, _ = gitRun(ctx, baseDir, "merge", "--abort")
			return "", fmt.Errorf("%w: %s into %s", ErrMergeConflict, session.branch, base)
		}
	}
	out, err := gitRun(ctx, baseDir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(out))
	// Publish the merged head onto the base branch ref; the scratch
	// worktree is detached, so the ref update is allowed.
	if _, err := gitRun(ctx, mirror, "update-ref", "refs/heads/"+base, head); err != nil {
		return "", fmt.Errorf("publish base: %w", err)
	}
	return head, nil
}

func (g *GitSandbox) Abort(ctx context.Context, sessionID string) error {
	session, err := g.resolve(sessionID)
	if err != nil {
		return nil // unknown session ids are a no-op by contract
	}
	return g.removeWorktree(ctx, session.project, session.worktree)
}

// harnessOf returns the attached adapter and the branch's runtime handle.
func (g *GitSandbox) harnessOf(branch string) (HarnessAdapter, RuntimeHandle, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.harnessEnabled {
		return nil, RuntimeHandle{}, false
	}
	handle, ok := g.harnessHandles[branch]
	if !ok {
		return nil, RuntimeHandle{}, false
	}
	return g.harness, handle, true
}

// RunRequirement implements the optional RequirementRunner capability
// (§12.5): with a harness adapter attached, the deterministic development
// step is replaced by the harness runtime executing the requirement inside
// the session worktree. The receipt is the loop's execution evidence.
func (g *GitSandbox) RunRequirement(ctx context.Context, sessionID string, job RequirementJob) (RunReceipt, error) {
	adapter, handle, ok := g.harnessOf(sessionID)
	if !ok {
		return RunReceipt{}, fmt.Errorf("%w: no harness runtime for session %s", ErrSessionUnknown, sessionID)
	}
	receipt, err := adapter.RunRequirement(ctx, handle, RequirementJob{
		SessionID: sessionID,
		Branch:    sessionID,
		Prompt:    job.Prompt,
	})
	if err != nil {
		return RunReceipt{}, err
	}
	if receipt.ProcessID != "" {
		g.mu.Lock()
		g.harnessHandles[sessionID] = RuntimeHandle{Runtime: adapter.RuntimeName(), ProcessID: receipt.ProcessID, StartedAt: handle.StartedAt}
		g.mu.Unlock()
	}
	return receipt, nil
}

// HarnessHealth reads the unified health result of a session's runtime
// (docs/design/harness-health.md); the adapter owns the native probe.
func (g *GitSandbox) HarnessHealth(ctx context.Context, sessionID string) (HealthStatus, error) {
	adapter, handle, ok := g.harnessOf(sessionID)
	if !ok {
		return HealthStatus{}, fmt.Errorf("%w: no harness runtime for session %s", ErrSessionUnknown, sessionID)
	}
	return adapter.Health(ctx, handle), nil
}

// HarnessResume continues an interrupted session runtime after a restart:
// a new process id and a bumped generation follow the recovery boundaries —
// unknown side effects keep the verification boundary, the git layer state
// (branch + worktree) stays authoritative.
func (g *GitSandbox) HarnessResume(ctx context.Context, sessionID string) (RunReceipt, error) {
	if _, err := g.resolve(sessionID); err != nil {
		return RunReceipt{}, err
	}
	g.mu.Lock()
	adapter := g.harness
	enabled := g.harnessEnabled
	var handle RuntimeHandle
	var gen int64
	if enabled {
		g.harnessGen[sessionID]++
		gen = g.harnessGen[sessionID]
		handle = RuntimeHandle{
			Runtime:   adapter.RuntimeName(),
			ProcessID: newProcessID(),
			StartedAt: time.Now().UTC(),
		}
		g.harnessHandles[sessionID] = handle
	}
	g.mu.Unlock()
	if !enabled {
		return RunReceipt{}, fmt.Errorf("%w: no harness runtime for session %s", ErrSessionUnknown, sessionID)
	}
	if err := adapter.Resume(ctx, handle, handle.ProcessID, gen); err != nil {
		return RunReceipt{}, err
	}
	return RunReceipt{ProcessID: handle.ProcessID, OK: true}, nil
}

func (g *GitSandbox) removeWorktree(ctx context.Context, project, worktree string) error {
	if _, err := os.Stat(worktree); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, err := gitRun(ctx, g.broker.MirrorPath(repoName(project)), "worktree", "remove", "--force", worktree); err != nil {
		// The mirror may be gone or the worktree already pruned: fall back
		// to dropping the directory after a prune.
		_, _ = gitRun(ctx, g.root, "worktree", "prune")
		return os.RemoveAll(worktree)
	}
	return nil
}

func inside(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// gitRun runs one bounded git command in dir with the same isolated,
// prompt-free environment discipline as gitbroker (no user config, no
// hooks, no autocrlf, fixed worker identity so merges can commit).
func gitRun(ctx context.Context, dir string, args ...string) ([]byte, error) {
	prefix := []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "commit.gpgsign=false",
		"-c", "core.autocrlf=false",
		"-c", "core.fsmonitor=false",
		"-c", "advice.detachedHead=false",
	}
	full := append(prefix, "-C", dir)
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=" + gitbroker.FixedAuthor,
		"GIT_AUTHOR_EMAIL=" + gitbroker.FixedEmail,
		"GIT_COMMITTER_NAME=" + gitbroker.FixedAuthor,
		"GIT_COMMITTER_EMAIL=" + gitbroker.FixedEmail,
		"LC_ALL=C",
		"PATH=" + os.Getenv("PATH"),
	}
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return out, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}
