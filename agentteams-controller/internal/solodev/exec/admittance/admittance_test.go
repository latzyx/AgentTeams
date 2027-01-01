package admittance

// Self-test: the kit's assertions hold against a contract-correct fake
// adapter and catch contract violations (empty status, silent OK receipt,
// reused process identity, silent start failures).

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// kitFakeAdapter is a contract-correct adapter double for the kit itself.
type kitFakeAdapter struct {
	name       string
	started    int
	processIDs []string
	receiptOK  bool
	resumeErr  error
	healthBad  bool
}

func (f *kitFakeAdapter) RuntimeName() string { return f.name }

func (f *kitFakeAdapter) StartRuntime(_ context.Context, spec exec.StartSpec) (exec.RuntimeHandle, error) {
	if spec.ControllerURL == "" || spec.TokenFile == "" || spec.Role == "" || spec.Team == "" || spec.Workspace == "" {
		return exec.RuntimeHandle{}, errors.New("incomplete launch variables")
	}
	f.started++
	pid := spec.ProcessID
	f.processIDs = append(f.processIDs, pid)
	return exec.RuntimeHandle{Runtime: f.name, ProcessID: pid, StartedAt: handleStartedAt}, nil
}

func (f *kitFakeAdapter) Health(_ context.Context, _ exec.RuntimeHandle) exec.HealthStatus {
	if f.healthBad {
		return exec.HealthStatus{Status: ""}
	}
	return exec.HealthStatus{Status: "ok", Reason: ""}
}

func (f *kitFakeAdapter) RunRequirement(_ context.Context, _ exec.RuntimeHandle, _ exec.RequirementJob) (exec.RunReceipt, error) {
	if f.receiptOK {
		return exec.RunReceipt{OK: true}, nil // deliberately bare: the kit must flag it
	}
	return exec.RunReceipt{OK: true, ProcessID: "pid", SessionID: "native-turn-1"}, nil
}

func (f *kitFakeAdapter) Resume(_ context.Context, _ exec.RuntimeHandle, _ string, _ int64) error {
	return f.resumeErr
}

var handleStartedAt = time.Now()

// fakeLive starts fake runtimes with caller-provided process ids: the spec's
// AGENTTEAMS_PROCESS_ID when present, otherwise a per-launch counter.
func fakeLive(a *kitFakeAdapter, ids ...string) Live {
	n := 0
	return func(_ context.Context) (exec.RuntimeHandle, func(), error) {
		id := ""
		if n < len(ids) {
			id = ids[n]
		}
		n++
		if id == "" {
			id = "pid-default"
		}
		h, err := a.StartRuntime(context.Background(), exec.StartSpec{
			Runtime: a.name, Role: "worker", Team: "web",
			Workspace: "/wt", ProcessID: id,
			ControllerURL: "http://controller", TokenFile: "/token",
		})
		if err != nil {
			return exec.RuntimeHandle{}, nil, err
		}
		return h, func() {}, nil
	}
}

func TestKitSelfTestPasses(t *testing.T) {
	adapter := &kitFakeAdapter{name: "fake"}
	if err := checkContract("fake", adapter); err != nil {
		t.Fatal(err)
	}
	// Health of an unknown handle is a valid "unknown".
	if err := checkContract("fake", &unknownHealthAdapter{inner: adapter}); err != nil {
		t.Fatal(err)
	}
}

type unknownHealthAdapter struct{ inner *kitFakeAdapter }

func (u *unknownHealthAdapter) RuntimeName() string { return u.inner.RuntimeName() }
func (u *unknownHealthAdapter) StartRuntime(ctx context.Context, s exec.StartSpec) (exec.RuntimeHandle, error) {
	return u.inner.StartRuntime(ctx, s)
}
func (u *unknownHealthAdapter) Health(_ context.Context, _ exec.RuntimeHandle) exec.HealthStatus {
	return exec.HealthStatus{Status: "unknown", Reason: "not started"}
}
func (u *unknownHealthAdapter) RunRequirement(ctx context.Context, h exec.RuntimeHandle, j exec.RequirementJob) (exec.RunReceipt, error) {
	return u.inner.RunRequirement(ctx, h, j)
}
func (u *unknownHealthAdapter) Resume(ctx context.Context, h exec.RuntimeHandle, p string, g int64) error {
	return u.inner.Resume(ctx, h, p, g)
}

func TestLifecycleHappyPath(t *testing.T) {
	adapter := &kitFakeAdapter{name: "fake"}
	live := fakeLive(adapter, "pid-1", "pid-2")
	if err := lifecycleChecks("fake", adapter, live); err != nil {
		t.Fatal(err)
	}
	if len(adapter.processIDs) < 2 {
		t.Fatal("kit must exercise at least two launches")
	}
}

func TestLifecycleCatchViolations(t *testing.T) {
	t.Run("bare OK receipt flagged", func(t *testing.T) {
		adapter := &kitFakeAdapter{name: "fake", receiptOK: true}
		if err := lifecycleChecks("fake", adapter, fakeLive(adapter, "a", "b")); err == nil ||
			!strings.Contains(err.Error(), "session evidence") {
			t.Fatalf("kit must flag a bare OK receipt, got: %v", err)
		}
	})
	t.Run("reused process id flagged", func(t *testing.T) {
		adapter := &kitFakeAdapter{name: "fake"}
		if err := lifecycleChecks("fake", adapter, fakeLive(adapter, "same", "same")); err == nil ||
			!strings.Contains(err.Error(), "new process id") {
			t.Fatalf("kit must flag a reused process id, got: %v", err)
		}
	})
	t.Run("resume failure flagged", func(t *testing.T) {
		adapter := &kitFakeAdapter{name: "fake", resumeErr: errors.New("no session")}
		if err := lifecycleChecks("fake", adapter, fakeLive(adapter, "a", "b")); err == nil ||
			!strings.Contains(err.Error(), "Resume") {
			t.Fatalf("kit must flag Resume failures, got: %v", err)
		}
	})
	t.Run("empty health status flagged", func(t *testing.T) {
		adapter := &kitFakeAdapter{name: "fake", healthBad: true}
		if err := lifecycleChecks("fake", adapter, fakeLive(adapter, "a", "b")); err == nil ||
			!strings.Contains(err.Error(), "ok|failed|unknown") {
			t.Fatalf("kit must flag an empty health status, got: %v", err)
		}
	})
	t.Run("empty runtime name flagged", func(t *testing.T) {
		if err := checkContract("", &kitFakeAdapter{name: " "}); err == nil ||
			!strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("kit must flag an empty runtime name, got: %v", err)
		}
	})
}

func TestStartFailureLoudness(t *testing.T) {
	// The kit's StartFailure flags a scenario that returns nil despite the
	// runtime never coming up. Wire the fake to fail internally but report
	// success — the kit must surface it through the error-based checker.
	silentFail := func(_ context.Context) error {
		return nil // broken adapter: fails to start but reports success
	}
	if err := startFailureCheck(&kitFakeAdapter{name: "fake"}, silentFail); err == nil ||
		!strings.Contains(err.Error(), "silent success") {
		t.Fatalf("kit must flag silent start failures, got: %v", err)
	}
}
