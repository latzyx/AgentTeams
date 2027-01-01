package exec

import (
	"context"
	"sync"
	"time"
)

// Harness adapter slot (docs/design/solo-dev-team.zh-CN.md §12.5): the
// execution layer can delegate the actual development work to a formal
// Harness runtime (codex, claudecode, qwenpaw, …) instead of the built-in
// deterministic executor. The abstraction mirrors the harness admission
// boundary in docs/design/harness-integration-guide.md — runtime startup,
// task/v1 collaboration, session receipts, recovery and the unified health
// contract — while the adapter implementations live in their independent
// Harness repositories. Core never embeds an SDK: adapters register here
// from their own repo (submodule / build injection), and nothing in this
// package imports a model SDK.
//
// Division of responsibility stays orthogonal:
//
//	git layer (GitSandbox)  — branch + worktree + merge-back (unchanged)
//	harness adapter         — who develops and verifies inside the worktree
//
// The loop engine only sees the optional RequirementRunner capability on
// Layer; when absent it keeps the deterministic executor.

// StartSpec is the runtime launch request, aligned with the harness launch
// variables: AGENTTEAMS_CONTROLLER_URL, AGENTTEAMS_AUTH_TOKEN_FILE (by
// reference, never a credential value), AGENTTEAMS_AGENT_ROLE,
// AGENTTEAMS_TEAM_NAME and AGENTTEAMS_PROCESS_ID.
type StartSpec struct {
	Runtime       string // harness name: codex | claudecode | qwenpaw | …
	Role          string // admission role: "worker" first; manager/leader later
	Team          string // solo-dev project name → AGENTTEAMS_TEAM_NAME
	Workspace     string // absolute worktree path the runtime operates on
	ProcessID     string // AGENTTEAMS_PROCESS_ID; caller-generated, new identity after restart
	ControllerURL string // AGENTTEAMS_CONTROLLER_URL (bridge appends /api/v1)
	TokenFile     string // AGENTTEAMS_AUTH_TOKEN_FILE path (credential by reference)
}

// RuntimeHandle identifies a started harness runtime.
type RuntimeHandle struct {
	Runtime   string    `json:"runtime"`
	ProcessID string    `json:"processId"`
	StartedAt time.Time `json:"startedAt"`
}

// HealthStatus consumes the unified health contract
// (docs/design/harness-health.md): the adapter interprets the native
// readiness/model probe inside the Harness repo; Core only reads the
// closed status set. Status is ok | failed | unknown.
type HealthStatus struct {
	Status    string    `json:"status"`
	Reason    string    `json:"reason,omitempty"`
	CheckedAt time.Time `json:"checkedAt,omitempty"`
}

// RequirementJob is one requirement handed to the harness runtime inside an
// existing execution session (the session's worktree is the workspace).
type RequirementJob struct {
	SessionID string `json:"sessionId"` // the branch (git layer session id)
	Branch    string `json:"branch"`
	Prompt    string `json:"prompt,omitempty"` // requirement title + body
}

// RunReceipt is the session receipt of a harness-run requirement. It
// carries the process identity and the native session/turn evidence so the
// loop timeline records real execution proof, not model prose.
type RunReceipt struct {
	ProcessID string `json:"processId,omitempty"`
	SessionID string `json:"sessionId,omitempty"` // native session/turn evidence
	Summary   string `json:"summary,omitempty"`
	OK        bool   `json:"ok"`
}

// HarnessAdapter is the pluggable adapter implemented in an independent
// Harness repository. Core-side code only calls the interface; admission
// acceptance follows docs/design/harness-integration-guide.md §7 (real SDK
// registration, real model requests, real sessions).
type HarnessAdapter interface {
	// RuntimeName reports the harness this adapter serves.
	RuntimeName() string
	// StartRuntime launches the harness with the formal entrypoint and
	// the given launch variables.
	StartRuntime(ctx context.Context, spec StartSpec) (RuntimeHandle, error)
	// Health reads the unified health result for the runtime.
	Health(ctx context.Context, handle RuntimeHandle) HealthStatus
	// RunRequirement runs one requirement in the runtime (task/v1 begin /
	// submit semantics or a native session) inside the session worktree,
	// returning the session receipt.
	RunRequirement(ctx context.Context, handle RuntimeHandle, job RequirementJob) (RunReceipt, error)
	// Resume continues an interrupted runtime: process_id / generation
	// semantics follow docs/design/harness-recovery-boundaries.md — a
	// restart re-registers with a new process id; unknown side effects
	// keep the verification boundary (never silently redo writes).
	Resume(ctx context.Context, handle RuntimeHandle, processID string, generation int64) error
}

// Adapter registry: Harness repositories inject their adapters at build
// time; Core ships none, so the harness mode degrades to the built-in
// deterministic executor until an adapter is registered.
var (
	adapterMu   sync.Mutex
	adapterRegs = map[string]func() HarnessAdapter{}
)

// RegisterAdapter makes an adapter implementation (from its own Harness
// repo) available to the execution layer.
func RegisterAdapter(name string, factory func() HarnessAdapter) {
	adapterMu.Lock()
	defer adapterMu.Unlock()
	adapterRegs[name] = factory
}

// Adapter returns a fresh adapter instance by name, or nil when the
// runtime has not been registered.
func Adapter(name string) HarnessAdapter {
	adapterMu.Lock()
	defer adapterMu.Unlock()
	if f, ok := adapterRegs[name]; ok {
		return f()
	}
	return nil
}

// RegisteredAdapters lists the registered harness names.
func RegisteredAdapters() []string {
	adapterMu.Lock()
	defer adapterMu.Unlock()
	out := make([]string, 0, len(adapterRegs))
	for name := range adapterRegs {
		out = append(out, name)
	}
	return out
}

// Runtime switching configuration:
//
//	AGENTTEAMS_SOLODEV_EXEC_RUNTIME = builtin (default) | harness
//	AGENTTEAMS_SOLODEV_EXEC_ADAPTER = harness adapter name (required by harness mode)
//
// "builtin" is the deterministic executor already shipped; "harness" hands
// development to a registered HarnessAdapter while the git layer keeps
// owning branches and merge-back.
const (
	EnvRuntime = "AGENTTEAMS_SOLODEV_EXEC_RUNTIME"
	EnvAdapter = "AGENTTEAMS_SOLODEV_EXEC_ADAPTER"

	RuntimeBuiltin = "builtin"
	RuntimeHarness = "harness"
)

// RequirementRunner is the optional Layer capability that replaces the
// deterministic development step with a harness runtime. The engine checks
// for it at runtime; layers without an attached adapter do not implement
// it and the loop keeps its built-in behavior.
type RequirementRunner interface {
	RunRequirement(ctx context.Context, sessionID string, job RequirementJob) (RunReceipt, error)
}
