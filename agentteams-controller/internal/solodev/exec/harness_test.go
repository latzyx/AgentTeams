package exec

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAdapter is a HarnessAdapter double for adapter-slot tests. Core ships
// no adapter; registration is what Harness repositories do.
type fakeAdapter struct {
	mu      sync.Mutex
	started []StartSpec
	runs    []string
	resumed int
}

func (f *fakeAdapter) RuntimeName() string { return "fake-harness" }

func (f *fakeAdapter) StartRuntime(_ context.Context, spec StartSpec) (RuntimeHandle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, spec)
	return RuntimeHandle{Runtime: spec.Runtime, ProcessID: spec.ProcessID, StartedAt: time.Now().UTC()}, nil
}

func (f *fakeAdapter) Health(_ context.Context, _ RuntimeHandle) HealthStatus {
	return HealthStatus{Status: "ok", Reason: "ok", CheckedAt: time.Now().UTC()}
}

func (f *fakeAdapter) RunRequirement(_ context.Context, _ RuntimeHandle, job RequirementJob) (RunReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, job.SessionID)
	return RunReceipt{ProcessID: "proc-1", SessionID: "native-turn-7", Summary: "developed in worktree", OK: true}, nil
}

func (f *fakeAdapter) Resume(context.Context, RuntimeHandle, string, int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed++
	return nil
}

// startFailAdapter fails at runtime start.
type startFailAdapter struct{ *fakeAdapter }

func (startFailAdapter) StartRuntime(context.Context, StartSpec) (RuntimeHandle, error) {
	return RuntimeHandle{}, errors.New("runtime unavailable")
}

// TestHarnessAdapterRegistry pins that Core ships no adapters and that a
// registered one (from its Harness repo) resolves by name.
func TestHarnessAdapterRegistry(t *testing.T) {
	if names := RegisteredAdapters(); len(names) != 0 {
		t.Fatalf("core must ship no adapters, got %v", names)
	}
	if Adapter("fake-harness") != nil {
		t.Fatal("unregistered adapter must be nil")
	}
	RegisterAdapter("fake-harness", func() HarnessAdapter { return &fakeAdapter{} })
	if Adapter("fake-harness") == nil {
		t.Fatal("registered adapter must resolve")
	}
}

// TestGitSandboxHarnessMode pins the adapter slot: sessions open with a
// harness runtime (harness:<runtime> sandbox + process id), the layer
// implements RequirementRunner and delegates, health and resume follow the
// recovery boundaries, delivery still merges back through the git
// contract, and detaching falls back to the deterministic executor.
func TestGitSandboxHarnessMode(t *testing.T) {
	ctx := context.Background()
	repo := initSourceRepo(t)
	layer := NewGitSandbox(t.TempDir())
	adapter := &fakeAdapter{}
	layer.SetHarness(adapter, true)

	if err := layer.BindProject(ctx, localBinding("web", repo)); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sess, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-h1", ControllerURL: "http://controller", TokenFile: "/run/secrets/token"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if sess.Sandbox != "harness:fake-harness" || sess.ProcessID == "" || sess.Generation != 1 {
		t.Fatalf("harness session: %+v", sess)
	}
	if len(adapter.started) != 1 {
		t.Fatalf("start calls: %+v", adapter.started)
	}
	spec := adapter.started[0]
	if spec.Role != "worker" || spec.Team != "web" || spec.Workspace == "" ||
		spec.ControllerURL != "http://controller" || spec.TokenFile != "/run/secrets/token" {
		t.Fatalf("start spec misaligned with harness launch variables: %+v", spec)
	}

	var runner RequirementRunner = layer
	receipt, err := runner.RunRequirement(ctx, sess.ID, RequirementJob{SessionID: sess.ID, Branch: sess.Branch, Prompt: "title"})
	if err != nil || !receipt.OK || receipt.ProcessID != "proc-1" {
		t.Fatalf("run requirement: %+v err=%v", receipt, err)
	}
	if len(adapter.runs) != 1 || adapter.runs[0] != sess.ID {
		t.Fatalf("adapter runs: %v", adapter.runs)
	}

	hs, err := layer.HarnessHealth(ctx, sess.ID)
	if err != nil || hs.Status != "ok" {
		t.Fatalf("health: %+v err=%v", hs, err)
	}
	if _, err := layer.RunRequirement(ctx, "agentteams/solodev/web/req-nope", RequirementJob{}); err == nil {
		t.Fatal("unknown session must fail")
	}

	// Delivery still merges back through the git contract.
	var fw FileWriter = layer
	if err := fw.WriteFile(ctx, sess.ID, "solodev/feature.js", "feature();\n"); err != nil {
		t.Fatal(err)
	}
	res, err := layer.Deliver(ctx, sess.ID, DeliverOptions{Message: "harness delivery"})
	if err != nil || res.MergedInto != "main" || res.MergeCommit == "" {
		t.Fatalf("deliver: %+v err=%v", res, err)
	}
	mirrorOut := gitIn(t, filepath.Join(layer.root, "mirrors", repoName("web")+".git"), "show", "main:solodev/feature.js")
	if !strings.Contains(mirrorOut, "feature()") {
		t.Fatalf("harness-mode delivery not merged: %q", mirrorOut)
	}

	// Resume after restart: new process id, bumped generation, adapter called.
	if _, err := layer.HarnessResume(ctx, sess.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if adapter.resumed != 1 {
		t.Fatalf("adapter resume not called: %d", adapter.resumed)
	}

	// Detach: back to the deterministic executor.
	layer.SetHarness(nil, false)
	sess2, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-h2"})
	if err != nil || sess2.Sandbox != "worktree" || sess2.ProcessID != "" {
		t.Fatalf("detached session: %+v err=%v", sess2, err)
	}
	// Detachment is runtime state: the runner capability exists but has no
	// harness runtime to serve a harness session anymore.
	var detachedRunner RequirementRunner = layer
	if _, err := detachedRunner.RunRequirement(ctx, sess.ID, RequirementJob{SessionID: sess.ID}); err == nil {
		t.Fatal("detached layer must not serve harness sessions")
	}
	if _, err := layer.HarnessHealth(ctx, sess.ID); err == nil {
		t.Fatal("health after detach must fail")
	}
}

// TestGitSandboxHarnessStartFailure pins that a failing runtime start is
// loud, not a silent fallback to the deterministic executor.
func TestGitSandboxHarnessStartFailure(t *testing.T) {
	ctx := context.Background()
	repo := initSourceRepo(t)
	layer := NewGitSandbox(t.TempDir())
	layer.SetHarness(startFailAdapter{&fakeAdapter{}}, true)
	if err := layer.BindProject(ctx, localBinding("web", repo)); err != nil {
		t.Fatal(err)
	}
	if _, err := layer.Open(ctx, Job{Project: "web", RequirementID: "req-hf"}); err == nil {
		t.Fatal("harness start failure must surface")
	}
}
