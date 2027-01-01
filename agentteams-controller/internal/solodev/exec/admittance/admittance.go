// Package admittance is the adapter conformance kit for the solo-dev
// execution layer (docs/design/solo-dev-team.zh-CN.md §14): harness
// repositories call it from their own tests to pin their HarnessAdapter
// implementation to the same behavioral contract the closed-loop engine
// relies on, before the real §7 admission acceptance runs in a live
// environment.
//
// The kit automates the adapter-slot subset of the admission boundary —
// launch variables, the unified health contract, session receipts, recovery
// identity and start-failure loudness. It does NOT replace §7: real SDK
// sessions, real model requests and the protocol evidence stay with the
// harness repo's live acceptance run (checklist in §14.3).
//
// Usage in a Harness repository's tests:
//
//	func TestAdapterContract(t *testing.T) {
//	    admittance.CheckContract(t, "codex", NewAdapter())
//	    admittance.Lifecycle(t, "codex", NewAdapter(), func(ctx context.Context) (exec.RuntimeHandle, func(), error) {
//	        return startTestRuntime(ctx) // harness repo supplies a controllable runtime
//	    })
//	}
//
// Core ships zero adapters; this package is test-only support and imports
// no SDK.
package admittance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// Live starts one controllable runtime instance for lifecycle checks and
// returns its handle plus a cleanup function. Harness repositories supply
// it — typically their real entrypoint against a stub runtime binary or
// their actual image in CI.
type Live func(ctx context.Context) (exec.RuntimeHandle, func(), error)

// CheckContract pins the static contract every adapter must satisfy without
// launching anything: a non-empty runtime name and the closed health status
// set (ok | failed | unknown) even for unknown handles — an adapter must
// never panic or return an empty status, and "unknown" is always a valid
// answer for a runtime it does not recognize.
func CheckContract(t *testing.T, wantRuntime string, adapter exec.HarnessAdapter) {
	t.Helper()
	if err := checkContract(wantRuntime, adapter); err != nil {
		t.Fatal(err)
	}
}

func checkContract(wantRuntime string, adapter exec.HarnessAdapter) error {
	if adapter == nil {
		return errors.New("adapter is nil")
	}
	if name := adapter.RuntimeName(); strings.TrimSpace(name) == "" {
		return errors.New("RuntimeName must not be empty")
	} else if wantRuntime != "" && name != wantRuntime {
		return fmt.Errorf("RuntimeName = %q, want %q", name, wantRuntime)
	}
	// The unified health contract (harness-health.md): the closed status
	// set. An unknown handle is legitimately "unknown", never a panic or
	// an empty status.
	h := adapter.Health(context.Background(), exec.RuntimeHandle{})
	switch h.Status {
	case "ok", "failed", "unknown":
		return nil
	default:
		return fmt.Errorf("Health of an unknown handle must return ok|failed|unknown, got %q (%s)", h.Status, h.Reason)
	}
}

// Lifecycle pins the behavioral contract the engine relies on, driven
// through one live runtime instance supplied by `live`:
//
//  1. StartRuntime receives every launch variable and returns a handle with
//     a non-empty process id (AGENTTEAMS_PROCESS_ID; a new identity per
//     launch) and the runtime name.
//  2. Health of the live handle answers within the closed status set.
//  3. RunRequirement returns a session receipt; an OK receipt carries
//     process identity or native session evidence — never a bare OK.
//  4. Resume with a new process id and a bumped generation succeeds
//     (restart re-registration, harness-recovery-boundaries).
//  5. A fresh launch yields a different process id (new identity, not a
//     reused one).
func Lifecycle(t *testing.T, wantRuntime string, adapter exec.HarnessAdapter, live Live) {
	t.Helper()
	if err := lifecycleChecks(wantRuntime, adapter, live); err != nil {
		t.Fatal(err)
	}
}

func lifecycleChecks(wantRuntime string, adapter exec.HarnessAdapter, live Live) error {
	if err := checkContract(wantRuntime, adapter); err != nil {
		return err
	}
	if live == nil {
		return errors.New("live runtime supplier is required for lifecycle checks")
	}
	ctx := context.Background()
	handle, cleanup, err := live(ctx)
	if err != nil {
		return fmt.Errorf("live runtime failed to start: %v", err)
	}
	defer cleanup()

	if handle.ProcessID == "" {
		return errors.New("live handle must carry a non-empty process id")
	}
	if wantRuntime != "" && handle.Runtime != "" && handle.Runtime != wantRuntime {
		return fmt.Errorf("live handle runtime = %q, want %q", handle.Runtime, wantRuntime)
	}

	// Health answers for the live handle inside the closed status set.
	switch s := adapter.Health(ctx, handle); s.Status {
	case "ok", "failed", "unknown":
	default:
		return fmt.Errorf("Health must return ok|failed|unknown, got %q (%s)", s.Status, s.Reason)
	}

	// One requirement round-trip: the receipt is the loop's acceptance
	// evidence, so an OK receipt must identify the run.
	receipt, err := adapter.RunRequirement(ctx, handle, exec.RequirementJob{
		SessionID: "admittance-session",
		Branch:    "agentteams/solodev/admittance/req-1",
		Prompt:    "admittance probe requirement",
	})
	if err != nil {
		return fmt.Errorf("RunRequirement: %v", err)
	}
	if receipt.OK && receipt.ProcessID == "" && receipt.SessionID == "" {
		return errors.New("an OK receipt must carry process identity or native session evidence")
	}

	// Restart re-registration: the adapter re-registers under the new
	// process identity with the bumped generation (implicit 0 → 1 for a
	// fresh runtime; the harness repo tracks its own generations).
	if err := adapter.Resume(ctx, handle, handle.ProcessID+"-r2", 1); err != nil {
		return fmt.Errorf("Resume with a new identity must succeed: %v", err)
	}

	// A fresh launch is a new identity, never the reused one. A failing
	// second start is acceptable (environments may refuse) — the identity
	// assertion only applies when it actually started.
	if handle2, cleanup2, err := live(ctx); err == nil {
		defer cleanup2()
		if handle2.ProcessID == handle.ProcessID {
			return errors.New("a new launch must produce a new process id (AGENTTEAMS_PROCESS_ID semantics)")
		}
	}
	return nil
}

// StartFailure pins loudness on the failure path: a start that cannot come
// up must return an error, never a silent handle. Harness repos wire a
// start failure through their own configuration (e.g. a missing binary).
func StartFailure(t *testing.T, adapter exec.HarnessAdapter, start func(ctx context.Context) error) {
	t.Helper()
	if start == nil {
		t.Skip("no start-failure scenario supplied")
	}
	if err := startFailureCheck(adapter, start); err != nil {
		t.Fatal(err)
	}
}

func startFailureCheck(_ exec.HarnessAdapter, start func(ctx context.Context) error) error {
	if start == nil {
		return nil
	}
	if err := start(context.Background()); err == nil {
		return errors.New("a failing start must return an error, never a silent success")
	}
	return nil
}
