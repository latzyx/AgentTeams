package gitbroker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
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

func makeLocalRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial")
	head := runGit(t, dir, "rev-parse", "HEAD")
	return dir, head
}

func testConfig(name, path string) RepoConfig {
	return RepoConfig{
		Name:              name,
		Source:            RepoSource{Kind: "local-path", Path: path},
		DefaultBranch:     "main",
		ProtectedBranches: []string{"main", "release/*"},
	}
}

func TestProbeEnsureMirrorPrepareCommitDiff(t *testing.T) {
	ctx := context.Background()
	repoDir, repoHead := makeLocalRepo(t)
	root := filepath.Join(t.TempDir(), "broker-root")
	b := New(root)
	cfg := testConfig("acme-web", repoDir)

	probe, err := b.Probe(ctx, cfg)
	if err != nil || !probe.Reachable || probe.HeadSHA != repoHead || probe.DefaultBranch != "main" {
		t.Fatalf("probe: %+v %v", probe, err)
	}
	mirror, err := b.EnsureMirror(ctx, cfg)
	if err != nil || mirror.HeadSHA != repoHead || mirror.DefaultBranch != "main" {
		t.Fatalf("mirror: %+v %v", mirror, err)
	}
	base, err := b.ResolveBase(ctx, mirror.MirrorDir, "main")
	if err != nil || base != repoHead {
		t.Fatalf("base: %s %v", base, err)
	}
	branch, err := TaskBranch("alpha", "main1", "exec1")
	if err != nil || branch != "agentteams/alpha/main1/exec1" {
		t.Fatalf("branch: %s %v", branch, err)
	}
	wt, err := b.WorktreePath("main1", "exec1", "acme-web")
	if err != nil {
		t.Fatal(err)
	}
	head, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: base, Protected: cfg.ProtectedBranches})
	if err != nil || head != base {
		t.Fatalf("prepare: %s %v", head, err)
	}
	// Idempotent prepare returns the same worktree and branch.
	again, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: base, Protected: cfg.ProtectedBranches})
	if err != nil || again != head {
		t.Fatalf("idempotent prepare: %s %v", again, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	obs, err := b.Observe(ctx, wt, base)
	if err != nil || !obs.Dirty || obs.Branch != branch {
		t.Fatalf("observe: %+v %v", obs, err)
	}
	// Install a failing hook in the mirror; commit must ignore it.
	hookDir := filepath.Join(mirror.MirrorDir, "hooks")
	_ = os.MkdirAll(hookDir, 0o755)
	hookPath := filepath.Join(hookDir, "pre-commit")
	_ = os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 1\n"), 0o755)

	rec, err := b.Commit(ctx, wt, branch, "feat: add feature", []string{"feature.txt"}, cfg.ProtectedBranches)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !ValidSHA(rec.SHA) || rec.Author != FixedAuthor || rec.SHA == base {
		t.Fatalf("commit record: %+v", rec)
	}
	obs, err = b.Observe(ctx, wt, base)
	if err != nil || obs.Dirty || obs.HeadSHA != rec.SHA || len(obs.Commits) != 1 || obs.Commits[0].SHA != rec.SHA {
		t.Fatalf("observe after commit: %+v %v", obs, err)
	}
	diff, err := b.Diff(ctx, wt, base, 1<<20)
	if err != nil || diff.HeadSHA != rec.SHA || !strings.Contains(diff.Diff, "feature.txt") || len(diff.Files) != 1 || diff.Files[0].Path != "feature.txt" {
		t.Fatalf("diff: %+v %v", diff, err)
	}
	// The original local repository must not be modified by broker work.
	if got := runGit(t, repoDir, "rev-parse", "HEAD"); got != repoHead {
		t.Fatalf("source repo HEAD changed: %s", got)
	}
	if out := runGit(t, repoDir, "branch", "--list", branch); out != "" {
		t.Fatalf("source repo gained broker branch: %s", out)
	}
	// Empty commit is rejected.
	if _, err := b.Commit(ctx, wt, branch, "no changes", []string{"feature.txt"}, cfg.ProtectedBranches); !errors.Is(err, ErrNothingToCommit) {
		t.Fatalf("expected nothing to commit, got %v", err)
	}
}

func TestPrepareValidationAndIsolation(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := makeLocalRepo(t)
	b := New(filepath.Join(t.TempDir(), "broker"))
	cfg := testConfig("acme-web", repoDir)
	mirror, err := b.EnsureMirror(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := b.ResolveBase(ctx, mirror.MirrorDir, "main")
	wt, _ := b.WorktreePath("main1", "exec1", "acme-web")

	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: "main", BaseSHA: base, Protected: cfg.ProtectedBranches}); !errors.Is(err, ErrProtectedBranch) {
		t.Fatalf("expected protected branch error, got %v", err)
	}
	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: "feature/x", BaseSHA: base, Protected: cfg.ProtectedBranches}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid branch error, got %v", err)
	}
	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: "agentteams/alpha/main1/exec1", BaseSHA: "not-a-sha", Protected: cfg.ProtectedBranches}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid base error, got %v", err)
	}
	// Two executions get distinct worktrees and branches and cannot see each
	// other's uncommitted work.
	b1, _ := TaskBranch("alpha", "main1", "exec1")
	b2, _ := TaskBranch("alpha", "main1", "exec2")
	wt2, _ := b.WorktreePath("main1", "exec2", "acme-web")
	if wt == wt2 {
		t.Fatal("worktree paths collided")
	}
	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: b1, BaseSHA: base, Protected: cfg.ProtectedBranches}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt2, Branch: b2, BaseSHA: base, Protected: cfg.ProtectedBranches}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wt, "one.txt"), []byte("one\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wt2, "two.txt"), []byte("two\n"), 0o644)
	if _, err := os.Stat(filepath.Join(wt2, "one.txt")); !os.IsNotExist(err) {
		t.Fatal("worktrees share files")
	}
	c1, err := b.Commit(ctx, wt, b1, "exec1 change", nil, cfg.ProtectedBranches)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := b.Commit(ctx, wt2, b2, "exec2 change", nil, cfg.ProtectedBranches)
	if err != nil {
		t.Fatal(err)
	}
	if c1.SHA == c2.SHA {
		t.Fatal("independent commits produced same sha")
	}
	if _, err := b.Commit(ctx, wt, b2, "wrong branch", []string{"one.txt"}, cfg.ProtectedBranches); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected branch mismatch, got %v", err)
	}
}

func TestCommitPathAndMessageGuards(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := makeLocalRepo(t)
	b := New(filepath.Join(t.TempDir(), "broker"))
	cfg := testConfig("acme-web", repoDir)
	mirror, err := b.EnsureMirror(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := b.ResolveBase(ctx, mirror.MirrorDir, "main")
	branch, _ := TaskBranch("alpha", "main1", "exec1")
	wt, _ := b.WorktreePath("main1", "exec1", "acme-web")
	if _, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: base, Protected: cfg.ProtectedBranches}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wt, "ok.txt"), []byte("ok\n"), 0o644)

	for _, bad := range []string{".git/config", ".git/hooks/pre-commit", "../escape.txt", "/abs.txt", "a/../b", "a\\b", ".GIT/x"} {
		_ = os.MkdirAll(filepath.Join(wt, "a"), 0o755)
		_ = os.WriteFile(filepath.Join(wt, "a", "b"), []byte("x"), 0o644)
		if _, err := b.Commit(ctx, wt, branch, "bad path", []string{bad}, cfg.ProtectedBranches); !errors.Is(err, ErrForbiddenPath) {
			t.Fatalf("path %q: expected forbidden, got %v", bad, err)
		}
	}
	if _, err := b.Commit(ctx, wt, branch, "   ", []string{"ok.txt"}, cfg.ProtectedBranches); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid message, got %v", err)
	}
	if _, err := b.Commit(ctx, wt, branch, strings.Repeat("x", MaxCommitMsg+1), []string{"ok.txt"}, cfg.ProtectedBranches); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected invalid message length, got %v", err)
	}
	// Nested repository / submodule is rejected.
	sub := filepath.Join(wt, "sub")
	_ = os.MkdirAll(sub, 0o755)
	_ = os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: elsewhere\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "x.txt"), []byte("x\n"), 0o644)
	if _, err := b.Commit(ctx, wt, branch, "submodule", []string{"sub"}, cfg.ProtectedBranches); !errors.Is(err, ErrSubmodule) {
		t.Fatalf("expected submodule error, got %v", err)
	}
	// Symlink escaping the worktree is rejected when its target resolves outside.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("secret\n"), 0o644)
	if err := os.Symlink(outside, filepath.Join(wt, "escape-link")); err == nil {
		if _, err := b.Commit(ctx, wt, branch, "symlink", []string{"escape-link"}, cfg.ProtectedBranches); !errors.Is(err, ErrPathEscape) {
			t.Fatalf("expected path escape, got %v", err)
		}
	}
	// A valid path still commits.
	if _, err := b.Commit(ctx, wt, branch, "valid", []string{"ok.txt"}, cfg.ProtectedBranches); err != nil {
		t.Fatalf("valid commit failed: %v", err)
	}
}

func TestLocalImportBundleAndLimits(t *testing.T) {
	ctx := context.Background()
	repoDir, repoHead := makeLocalRepo(t)
	bundle := filepath.Join(t.TempDir(), "repo.bundle")
	runGit(t, repoDir, "bundle", "create", bundle, "--all")
	b := New(filepath.Join(t.TempDir(), "broker"))
	cfg := RepoConfig{
		Name:          "bundle-repo",
		Source:        RepoSource{Kind: "local-import", Path: bundle},
		DefaultBranch: "main",
		Limits:        Limits{MaxMirrorBytes: 1 << 30},
	}
	probe, err := b.Probe(ctx, cfg)
	if err != nil || probe.HeadSHA != repoHead {
		t.Fatalf("probe bundle: %+v %v", probe, err)
	}
	mirror, err := b.EnsureMirror(ctx, cfg)
	if err != nil || mirror.HeadSHA != repoHead {
		t.Fatalf("import mirror: %+v %v", mirror, err)
	}
	head, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: mustWorktree(t, b, "main1", "exec1", "bundle-repo"), Branch: "agentteams/alpha/main1/exec1", BaseSHA: repoHead})
	if err != nil || head != repoHead {
		t.Fatalf("prepare from bundle: %s %v", head, err)
	}
	limited := cfg
	limited.Name = "limited-repo"
	limited.Limits.MaxMirrorBytes = 1
	if _, err := b.EnsureMirror(ctx, limited); !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected limit exceeded, got %v", err)
	}
}

func mustWorktree(t *testing.T, b *Broker, task, exec, repo string) string {
	t.Helper()
	wt, err := b.WorktreePath(task, exec, repo)
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestConcurrentPrepareAndCommit(t *testing.T) {
	ctx := context.Background()
	repoDir, _ := makeLocalRepo(t)
	b := New(filepath.Join(t.TempDir(), "broker"))
	cfg := testConfig("acme-web", repoDir)
	mirror, err := b.EnsureMirror(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := b.ResolveBase(ctx, mirror.MirrorDir, "main")
	branch, _ := TaskBranch("alpha", "main1", "exec1")
	wt, _ := b.WorktreePath("main1", "exec1", "acme-web")

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			head, err := b.Prepare(ctx, PrepareRequest{MirrorDir: mirror.MirrorDir, Worktree: wt, Branch: branch, BaseSHA: base, Protected: cfg.ProtectedBranches})
			if err != nil {
				errs <- err
				return
			}
			if head != base {
				errs <- errors.New("unexpected head " + head)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent prepare: %v", err)
	}
	_ = os.WriteFile(filepath.Join(wt, "f.txt"), []byte("x\n"), 0o644)
	if _, err := b.Commit(ctx, wt, branch, "concurrent", nil, cfg.ProtectedBranches); err != nil {
		t.Fatal(err)
	}
}

func TestDevDocV1Compatibility(t *testing.T) {
	v1 := []byte(`{"version":1,"taskId":"main1","repositories":[{"repo":"org/repo","directory":"repo","base":"main","baseSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","branch":"dev/t1","head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","dirty":false,"files":[],"executionId":"t1","worker":"dev","status":"local"}]}`)
	doc, err := ParseDevDoc(v1, "main1")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != 2 || len(doc.Repositories) != 0 || len(doc.Observations) != 1 {
		t.Fatalf("unexpected parsed doc: %+v", doc)
	}
	base := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	doc.UpsertExecution("acme-web", "local-path", BaseRef{Ref: "main", SHA: base}, ExecutionRecord{
		ExecutionID: "t1", Worker: "dev", Branch: "agentteams/alpha/main1/t1", BaseSHA: base, HeadSHA: base, State: "prepared",
	})
	raw, err := doc.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var check map[string]any
	if err := json.Unmarshal(raw, &check); err != nil {
		t.Fatal(err)
	}
	if int(check["version"].(float64)) != 2 || len(check["observations"].([]any)) != 1 {
		t.Fatalf("marshaled doc lost data: %s", raw)
	}
	reparsed, err := ParseDevDoc(raw, "main1")
	if err != nil {
		t.Fatal(err)
	}
	if r, e := reparsed.FindExecution("acme-web", "t1"); r == nil || e == nil || e.BaseSHA != base {
		t.Fatalf("roundtrip failed: %+v", reparsed)
	}
	if _, err := ParseDevDoc([]byte(`{"version":2,"taskId":"other","repositories":[]}`), "main1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected task mismatch conflict, got %v", err)
	}
}
