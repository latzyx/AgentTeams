package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func gitTestRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@local",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func makeServerTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	gitTestRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestRun(t, dir, "add", "README.md")
	gitTestRun(t, dir, "commit", "-m", "initial")
	return dir, gitTestRun(t, dir, "rev-parse", "HEAD")
}

func setupGitTest(t *testing.T, repoDir string, allowedTeams ...string) (*TaskHandler, *GitHandler, *ossfake.Memory) {
	t.Helper()
	t.Setenv("AGENTTEAMS_GIT_ROOT", filepath.Join(t.TempDir(), "git-root"))
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{
		"assigned_to": "dev", "main_task_id": "parent", "project_id": "",
		"execution": map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "p", "state": "active"},
	}))
	parent := "teams/alpha-team/shared/tasks/parent/meta.json"
	putTask(store, parent, taskMeta(map[string]any{"task_id": "parent", "task_kind": "main", "tasks": []taskIndexNode{{TaskID: "t1", AssignedTo: "dev"}}}))
	th := newTaskTestHandler(t, store, team("alpha-team"))
	th.recovery = NewTaskRecoveryHandler(th, ServerDeps{})
	th.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance-1", "codex", nil
	}
	gh := NewGitHandler(ServerDeps{OSS: th.oss, Client: th.client, Namespace: "default"}, th)
	if repoDir != "" {
		spec := map[string]any{
			"source":        map[string]any{"kind": "local-path", "path": repoDir},
			"defaultBranch": "main",
		}
		if len(allowedTeams) > 0 {
			spec["allowedTeams"] = allowedTeams
		}
		body, _ := json.Marshal(map[string]any{"name": "acme-web", "spec": spec})
		r := httptest.NewRequest(http.MethodPost, "/api/v1/repositories", strings.NewReader(string(body)))
		w := httptest.NewRecorder()
		gh.CreateRepository(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}))
		if w.Code != http.StatusCreated {
			t.Fatalf("create repository: %d %s", w.Code, w.Body.String())
		}
	}
	return th, gh, store
}

func TestRepositoryCRUDAndProbe(t *testing.T) {
	repoDir, head := makeServerTestRepo(t)
	_, gh, _ := setupGitTest(t, "")
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	humanAlpha := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Team: "alpha-team", Teams: []string{"alpha-team"}}
	humanBeta := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", Team: "beta-team", Teams: []string{"beta-team"}}
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}

	do := func(method, target, body string, caller *authpkg.CallerIdentity, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		if name := strings.TrimPrefix(target, "/api/v1/repositories/"); name != target && name != "" {
			r.SetPathValue("name", name)
		}
		w := httptest.NewRecorder()
		handler(w, withCaller(r, caller))
		return w
	}

	// Reject credentials embedded in a remote URL and relative local paths.
	badBodies := []string{
		`{"name":"bad","spec":{"source":{"kind":"remote","url":"https://user:pass@example.com/org/repo.git"}}}`,
		`{"name":"bad","spec":{"source":{"kind":"local-path","path":"relative/path"}}}`,
		`{"name":"bad","spec":{"source":{"kind":"local-path","path":"` + strings.ReplaceAll(repoDir, `\`, `\\`) + `"},"sync":{"lfs":true}}}`,
		`{"name":"Bad Name","spec":{"source":{"kind":"local-path","path":"` + strings.ReplaceAll(repoDir, `\`, `\\`) + `"}}}`,
	}
	for _, body := range badBodies {
		if w := do(http.MethodPost, "/api/v1/repositories", body, admin, gh.CreateRepository); w.Code != http.StatusBadRequest {
			t.Fatalf("bad create %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	// Only admin/manager may create.
	goodBody := `{"name":"acme-web","spec":{"source":{"kind":"local-path","path":"` + strings.ReplaceAll(repoDir, `\`, `\\`) + `"},"allowedTeams":["alpha-team"],"authRef":{"kind":"secret","name":"git-acme"}}}`
	if w := do(http.MethodPost, "/api/v1/repositories", goodBody, humanAlpha, gh.CreateRepository); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin create: %d", w.Code)
	}
	w := do(http.MethodPost, "/api/v1/repositories", goodBody, admin, gh.CreateRepository)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	status := created["status"].(map[string]any)
	if status["reachable"] != true || status["defaultBranchHead"] != head {
		t.Fatalf("probe status: %v", status)
	}
	if strings.Contains(w.Body.String(), "pass") {
		t.Fatalf("response leaked secret-like value")
	}
	// Duplicate create conflicts.
	if w := do(http.MethodPost, "/api/v1/repositories", goodBody, admin, gh.CreateRepository); w.Code != http.StatusConflict {
		t.Fatalf("duplicate create: %d", w.Code)
	}
	// Scoped reads follow allowedTeams and hide other teams as 404.
	if w := do(http.MethodGet, "/api/v1/repositories/acme-web", "", humanAlpha, gh.GetRepository); w.Code != http.StatusOK {
		t.Fatalf("human read: %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, "/api/v1/repositories/acme-web", "", humanBeta, gh.GetRepository); w.Code != http.StatusNotFound {
		t.Fatalf("cross-team read: %d", w.Code)
	}
	if w := do(http.MethodGet, "/api/v1/repositories/acme-web", "", worker, gh.GetRepository); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
		t.Fatalf("worker read: %d", w.Code)
	}
	w = do(http.MethodGet, "/api/v1/repositories", "", humanBeta, gh.ListRepositories)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "acme-web") {
		t.Fatalf("cross-team list leaked: %d %s", w.Code, w.Body.String())
	}
	w = do(http.MethodGet, "/api/v1/repositories", "", humanAlpha, gh.ListRepositories)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "acme-web") {
		t.Fatalf("team list missing: %d %s", w.Code, w.Body.String())
	}
	// Update (keep the repository usable for later validation).
	upd := `{"spec":{"source":{"kind":"local-path","path":"` + strings.ReplaceAll(repoDir, `\`, `\\`) + `"},"allowedTeams":["alpha-team"],"protectedBranches":["main","release/*"]}}`
	if w := do(http.MethodPut, "/api/v1/repositories/acme-web", upd, admin, gh.UpdateRepository); w.Code != http.StatusOK {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodDelete, "/api/v1/repositories/acme-web", "", admin, gh.DeleteRepository); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, "/api/v1/repositories/acme-web", "", admin, gh.GetRepository); w.Code != http.StatusNotFound {
		t.Fatalf("get after delete: %d", w.Code)
	}
}

func TestTaskGitPrepareStatusDiffCommit(t *testing.T) {
	repoDir, head := makeServerTestRepo(t)
	th, gh, store := setupGitTest(t, repoDir, "alpha-team")
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}
	otherWorker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "beta-team"}
	humanAlpha := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Team: "alpha-team", Teams: []string{"alpha-team"}}

	call := func(method, target, body string, caller *authpkg.CallerIdentity, process string, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		r.SetPathValue("id", "t1")
		if process != "" {
			r.Header.Set("X-AgentTeams-Process-ID", process)
		}
		w := httptest.NewRecorder()
		handler(w, withCaller(r, caller))
		return w
	}
	prepareBody := `{"repo":"acme-web"}`

	// Stale process id is rejected; another team's worker cannot see the task.
	if w := call(http.MethodPost, "/api/v1/tasks/t1/git/prepare", prepareBody, worker, "stale", gh.PrepareTaskGit); w.Code != http.StatusConflict {
		t.Fatalf("stale process: %d %s", w.Code, w.Body.String())
	}
	if w := call(http.MethodPost, "/api/v1/tasks/t1/git/prepare", prepareBody, otherWorker, "p", gh.PrepareTaskGit); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
		t.Fatalf("other team prepare: %d %s", w.Code, w.Body.String())
	}
	// Missing repository is 404.
	if w := call(http.MethodPost, "/api/v1/tasks/t1/git/prepare", `{"repo":"missing-repo"}`, worker, "p", gh.PrepareTaskGit); w.Code != http.StatusNotFound {
		t.Fatalf("missing repo: %d %s", w.Code, w.Body.String())
	}

	w := call(http.MethodPost, "/api/v1/tasks/t1/git/prepare", prepareBody, worker, "p", gh.PrepareTaskGit)
	if w.Code != http.StatusOK {
		t.Fatalf("prepare: %d %s", w.Code, w.Body.String())
	}
	var prep map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &prep)
	branch := prep["branch"].(string)
	wt := prep["worktree"].(string)
	if branch != "agentteams/alpha-team/parent/t1" || prep["baseSha"] != head || prep["state"] != "prepared" {
		t.Fatalf("prepare response: %v", prep)
	}
	if _, err := os.Stat(filepath.Join(wt, "README.md")); err != nil {
		t.Fatalf("worktree missing checkout: %v", err)
	}
	// No .git is written into shared task storage.
	if _, err := os.Stat(filepath.Join(wt, "workspace")); err == nil {
		t.Fatal("unexpected workspace inside worktree")
	}
	// Idempotent prepare returns the same branch/base/worktree.
	w2 := call(http.MethodPost, "/api/v1/tasks/t1/git/prepare", prepareBody, worker, "p", gh.PrepareTaskGit)
	if w2.Code != http.StatusOK {
		t.Fatalf("idempotent prepare: %d %s", w2.Code, w2.Body.String())
	}
	var prep2 map[string]any
	_ = json.Unmarshal(w2.Body.Bytes(), &prep2)
	if prep2["branch"] != branch || prep2["baseSha"] != head || prep2["worktree"] != wt {
		t.Fatalf("idempotent prepare changed identity: %v", prep2)
	}
	// Authoritative v2 document lives under teams/<team>/shared/development.
	devKey := "teams/alpha-team/shared/development/parent.json"
	devRaw, err := store.GetObject(context.Background(), devKey)
	if err != nil {
		t.Fatal(err)
	}
	var dev map[string]any
	if err := json.Unmarshal(devRaw, &dev); err != nil || int(dev["version"].(float64)) != 2 || dev["taskId"] != "parent" {
		t.Fatalf("development doc: %s", devRaw)
	}

	// Legacy branch report on the v2 document is stored as an observation and
	// does not overwrite authoritative execution fields.
	legacy := `{"repo":"org/repo","directory":"repo","branch":"dev/t1","base":"main","baseSha":"` + head + `","head":"` + head + `","files":[]}`
	lw := call(http.MethodPost, "/api/v1/tasks/t1/branch", legacy, worker, "p", th.ReportTaskBranch)
	if lw.Code != http.StatusOK {
		t.Fatalf("legacy branch report on v2: %d %s", lw.Code, lw.Body.String())
	}
	devRaw, _ = store.GetObject(context.Background(), devKey)
	var dev2 map[string]any
	_ = json.Unmarshal(devRaw, &dev2)
	if int(dev2["version"].(float64)) != 2 || len(dev2["observations"].([]any)) != 1 {
		t.Fatalf("legacy observation missing: %s", devRaw)
	}
	if len(dev2["repositories"].([]any)) != 1 {
		t.Fatalf("authoritative repository overwritten: %s", devRaw)
	}

	// Write a file in the worktree and commit through the broker.
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Forbidden paths are rejected before git runs.
	for _, bad := range []string{`.git/config`, `.git/hooks/pre-commit`, `../escape.txt`} {
		body, _ := json.Marshal(map[string]any{"repo": "acme-web", "message": "bad", "paths": []string{bad}})
		if w := call(http.MethodPost, "/api/v1/tasks/t1/git/commit", string(body), worker, "p", gh.CommitTaskGit); w.Code != http.StatusForbidden {
			t.Fatalf("bad path %s: %d %s", bad, w.Code, w.Body.String())
		}
	}
	commitBody := `{"repo":"acme-web","message":"feat: add feature","paths":["feature.txt"]}`
	w = call(http.MethodPost, "/api/v1/tasks/t1/git/commit", commitBody, worker, "p", gh.CommitTaskGit)
	if w.Code != http.StatusOK {
		t.Fatalf("commit: %d %s", w.Code, w.Body.String())
	}
	var committed map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &committed)
	commit := committed["commit"].(map[string]any)
	sha := commit["sha"].(string)
	if len(sha) != 40 || sha == head || commit["author"] != "AgentTeams Worker" {
		t.Fatalf("commit result: %v", committed)
	}
	// No changes now -> 409.
	if w := call(http.MethodPost, "/api/v1/tasks/t1/git/commit", commitBody, worker, "p", gh.CommitTaskGit); w.Code != http.StatusConflict {
		t.Fatalf("empty commit: %d %s", w.Code, w.Body.String())
	}

	// Status (readable by scoped human) includes authoritative + live data.
	w = call(http.MethodGet, "/api/v1/tasks/t1/git/status", "", humanAlpha, "", gh.GetTaskGitStatus)
	if w.Code != http.StatusOK {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if int(st["version"].(float64)) != 2 || len(st["live"].([]any)) != 1 {
		t.Fatalf("status body: %v", st)
	}
	live := st["live"].([]any)[0].(map[string]any)
	obs := live["observation"].(map[string]any)
	if obs["headSha"] != sha || obs["dirty"] != false || len(obs["commits"].([]any)) != 1 {
		t.Fatalf("live observation: %v", obs)
	}
	// Diff includes the committed file.
	w = call(http.MethodGet, "/api/v1/tasks/t1/git/diff?repo=acme-web&executionId=t1", "", admin, "", gh.GetTaskGitDiff)
	if w.Code != http.StatusOK {
		t.Fatalf("diff: %d %s", w.Code, w.Body.String())
	}
	var diff map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &diff)
	if diff["headSha"] != sha || !strings.Contains(diff["diff"].(string), "feature.txt") {
		t.Fatalf("diff body: %v", diff)
	}
	if len(diff["files"].([]any)) != 1 {
		t.Fatalf("diff files: %v", diff["files"])
	}

	// Audit events were durably recorded.
	auditKey := "audit/" + time.Now().UTC().Format("2006-01-02") + ".jsonl"
	auditRaw, err := store.GetObject(context.Background(), auditKey)
	if err != nil {
		t.Fatalf("audit object: %v", err)
	}
	for _, action := range []string{"git_repo_register", "git_prepare", "git_commit"} {
		if !strings.Contains(string(auditRaw), action) {
			t.Fatalf("audit missing %s: %s", action, auditRaw)
		}
	}
	if strings.Contains(string(auditRaw), "feature.txt") {
		t.Fatalf("audit leaked commit details: %s", auditRaw)
	}
}
