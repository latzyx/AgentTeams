package exec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// initSourceRepo creates a local repository with one commit on main so a
// project can bind to it via the local-path source kind.
func initSourceRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-b", "main")
	gitIn(t, dir, "config", "user.email", "test@local")
	gitIn(t, dir, "config", "user.name", "Test")
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-m", "init")
	return dir
}

func localBinding(project, repoDir string) Binding {
	return Binding{
		Project:    project,
		Source:     RepoSource{Kind: "local-path", Path: repoDir},
		BaseBranch: "main",
	}
}

func TestFromEnvSelection(t *testing.T) {
	if layer, err := FromEnv("", ""); layer != nil || err != nil {
		t.Fatalf("empty env must mean embedded (nil): %v %v", layer, err)
	}
	if layer, err := FromEnv("off", ""); layer != nil || err != nil {
		t.Fatalf("off must disable the layer: %v %v", layer, err)
	}
	if layer, err := FromEnv("embedded", ""); layer == nil || layer.Name() != NameEmbedded {
		t.Fatalf("embedded must resolve: %v %v", layer, err)
	}
	if _, err := FromEnv("git-sandbox", ""); err == nil {
		t.Fatal("git-sandbox without root must error")
	}
	layer, err := FromEnv("git-sandbox", t.TempDir())
	if err != nil || layer.Name() != NameGitSandbox || !layer.Enabled() {
		t.Fatalf("git-sandbox must resolve enabled: %v %v", layer, err)
	}
	if _, err := FromEnv("bogus", ""); err == nil {
		t.Fatal("unknown layer must error")
	}
}

// TestGitSandboxLifecycle pins the full P1 contract against a real git
// repository: bind → open (branch) → write → observe → deliver (merge-back
// into base) → worktree cleaned, branch kept, base advanced.
func TestGitSandboxLifecycle(t *testing.T) {
	ctx := context.Background()
	repo := initSourceRepo(t)
	layer := NewGitSandbox(t.TempDir())

	if err := layer.BindProject(ctx, localBinding("web", repo)); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, ok := layer.BindingOf("web"); !ok {
		t.Fatal("binding not recorded")
	}
	if err := layer.BindProject(ctx, Binding{Project: "Bad_Name", Source: RepoSource{Kind: "local-path", Path: repo}}); err == nil {
		t.Fatal("invalid project must be rejected")
	}
	if err := layer.BindProject(ctx, Binding{Project: "x", Source: RepoSource{Kind: "nope"}}); err == nil {
		t.Fatal("invalid source kind must be rejected")
	}
	if _, err := layer.Open(ctx, Job{Project: "unbound", RequirementID: "req-1"}); !errors.Is(err, ErrNotBound) {
		t.Fatalf("unbound open: %v", err)
	}

	sess, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-abc123"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantBranch := "agentteams/solodev/web/req-abc123"
	if sess.Branch != wantBranch || sess.Sandbox != "worktree" || sess.BaseSHA == "" || sess.Head == "" {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if sess.ID != wantBranch {
		t.Fatalf("session id must be the branch: %q", sess.ID)
	}

	// File writer capability scoped to the session worktree.
	var fw FileWriter = layer
	if err := fw.WriteFile(ctx, sess.ID, "solodev/validation.js", "const validators = {};\nfunction f(input) { return !!input; }\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := fw.WriteFile(ctx, sess.ID, "../escape.txt", "nope"); err == nil {
		t.Fatal("path escape must be rejected")
	}
	if err := fw.WriteFile(ctx, sess.ID, "solo-dev/../..//etc/passwd", "nope"); err == nil {
		t.Fatal("invalid rel path must be rejected")
	}
	if got, _ := fw.ReadFile(ctx, sess.ID, "solodev/validation.js"); !strings.Contains(got, "validators") {
		t.Fatalf("read back: %q", got)
	}
	if got, _ := fw.ReadFile(ctx, sess.ID, "solodev/missing.js"); got != "" {
		t.Fatalf("missing file must read empty: %q", got)
	}

	obs, err := layer.Observe(ctx, sess.ID)
	if err != nil || !obs.Dirty || obs.Branch != wantBranch {
		t.Fatalf("observe: %+v err=%v", obs, err)
	}
	if len(obs.Files) == 0 {
		t.Fatalf("observe files empty: %+v", obs)
	}
	if _, err := layer.Observe(ctx, "agentteams/solodev/web/req-nope"); err == nil {
		t.Fatal("observe of unknown session must fail")
	}

	res, err := layer.Deliver(ctx, sess.ID, DeliverOptions{Message: "solo-dev: add validation"})
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if res.Branch != wantBranch || res.MergedInto != "main" || res.MergeCommit == "" {
		t.Fatalf("deliver result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(layer.root, "worktrees", "web", "req-abc123", repoName("web"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session worktree must be cleaned: %v", err)
	}

	// The base branch in the mirror advanced and carries the change.
	mirrorOut := gitIn(t, filepath.Join(layer.root, "mirrors", repoName("web")+".git"), "show", "main:solodev/validation.js")
	if !strings.Contains(mirrorOut, "validators") {
		t.Fatalf("merged content missing in base: %q", mirrorOut)
	}
	// The branch itself is kept for inspection.
	if branchHead := gitIn(t, filepath.Join(layer.root, "mirrors", repoName("web")+".git"), "rev-parse", "--verify", wantBranch); branchHead == "" {
		t.Fatal("branch must be kept after delivery")
	}

	// Abort of a delivered session is a no-op.
	if err := layer.Abort(ctx, sess.ID); err != nil {
		t.Fatalf("abort after deliver: %v", err)
	}
}

// TestGitSandboxMergeConflict pins that conflicting deliveries surface
// ErrMergeConflict (needs_human), never a forced push: two branches change
// the same new file differently; the second delivery conflicts.
func TestGitSandboxMergeConflict(t *testing.T) {
	ctx := context.Background()
	repo := initSourceRepo(t)
	layer := NewGitSandbox(t.TempDir())
	if err := layer.BindProject(ctx, localBinding("api", repo)); err != nil {
		t.Fatalf("bind: %v", err)
	}

	first, err := layer.Open(ctx, Job{Project: "api", RequirementID: "req-aaaa"})
	if err != nil {
		t.Fatalf("open first: %v", err)
	}
	second, err := layer.Open(ctx, Job{Project: "api", RequirementID: "req-bbbb"})
	if err != nil {
		t.Fatalf("open second: %v", err)
	}
	var fw FileWriter = layer
	// Same file, different content → add/add conflict on merge.
	if err := fw.WriteFile(ctx, first.ID, "solodev/shared.js", "version = 'first';\n"); err != nil {
		t.Fatal(err)
	}
	if err := fw.WriteFile(ctx, second.ID, "solodev/shared.js", "version = 'second';\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := layer.Deliver(ctx, second.ID, DeliverOptions{}); err != nil {
		t.Fatalf("deliver second: %v", err)
	}
	_, err = layer.Deliver(ctx, first.ID, DeliverOptions{})
	if !errors.Is(err, ErrMergeConflict) {
		t.Fatalf("expected merge conflict, got %v", err)
	}
	// Conflict path must not leave the scratch merge dirty: the base still
	// carries the second delivery's content.
	mirrorOut := gitIn(t, filepath.Join(layer.root, "mirrors", repoName("api")+".git"), "show", "main:solodev/shared.js")
	if !strings.Contains(mirrorOut, "second") {
		t.Fatalf("base content after conflict: %q", mirrorOut)
	}
	// The conflicting branch survives for human inspection.
	if err := layer.Abort(ctx, first.ID); err != nil {
		t.Fatalf("abort conflicting session: %v", err)
	}
}

// TestGitSandboxOpenIdempotent pins that re-opening the same requirement
// resumes the same branch and that delivered sessions reopen on the merged
// head, enabling follow-up rounds.
func TestGitSandboxOpenIdempotent(t *testing.T) {
	ctx := context.Background()
	repo := initSourceRepo(t)
	layer := NewGitSandbox(t.TempDir())
	if err := layer.BindProject(ctx, localBinding("web", repo)); err != nil {
		t.Fatalf("bind: %v", err)
	}
	s1, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-idem1"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s2, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-idem1"})
	if err != nil || s2.Branch != s1.Branch {
		t.Fatalf("reopen must reuse branch: %+v vs %+v err=%v", s2, s1, err)
	}
	var fw FileWriter = layer
	if err := fw.WriteFile(ctx, s1.ID, "solodev/a.js", "a();\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := layer.Deliver(ctx, s1.ID, DeliverOptions{}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	// Follow-up round on the same requirement after delivery.
	s3, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-idem1"})
	if err != nil {
		t.Fatalf("reopen after deliver: %v", err)
	}
	if s3.Branch != s1.Branch {
		t.Fatalf("branch changed: %s", s3.Branch)
	}
	if err := fw.WriteFile(ctx, s3.ID, "solodev/b.js", "b();\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := layer.Deliver(ctx, s3.ID, DeliverOptions{}); err != nil {
		t.Fatalf("second deliver: %v", err)
	}
	mirrorOut := gitIn(t, filepath.Join(layer.root, "mirrors", repoName("web")+".git"), "show", "main:solodev/b.js")
	if !strings.Contains(mirrorOut, "b()") {
		t.Fatalf("follow-up merge missing: %q", mirrorOut)
	}
}
