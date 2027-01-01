// Package exec defines the pluggable execution layer of the solo-dev closed
// loop (docs/design/solo-dev-team.zh-CN.md §12): per-project independent
// repositories, an automatically opened branch per requirement and a sandbox
// run environment, with merge-back on delivery. The loop orchestration in
// internal/solodev depends only on the Layer interface here — implementations
// are replaceable and the whole layer can be switched off, falling back to
// the embedded in-document example workspace.
package exec

import (
	"context"
	"errors"
	"fmt"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gitbroker"
)

// Layer is the only execution-layer abstraction the closed loop depends on.
// Implementations: Embedded (default no-op, the loop keeps its in-document
// workspace) and GitSandbox (gitbroker mirror + per-requirement worktree on
// an agentteams/solodev/<project>/<reqId> branch, ff-only merge-back on
// delivery). A container-backed sandbox is a future implementation of the
// same interface.
type Layer interface {
	// Name returns the implementation identifier: embedded | git-sandbox.
	Name() string
	// Enabled reports whether the layer takes over execution. An inactive
	// layer (or a nil one) means the loop keeps its embedded behavior.
	Enabled() bool

	// BindProject attaches a project to its independent repository
	// ownership and prepares the execution layer for it (mirror etc.).
	BindProject(ctx context.Context, b Binding) error
	// BindingOf returns the current binding of a project.
	BindingOf(project string) (Binding, bool)

	// Open starts (or idempotently resumes) the execution session of one
	// requirement: opens the branch, prepares the worktree and starts the
	// sandbox environment.
	Open(ctx context.Context, job Job) (Session, error)

	// Observe returns the live branch state of a session for the dashboard
	// and the loop's regression checks.
	Observe(ctx context.Context, sessionID string) (Observation, error)

	// Deliver commits the session's changes and merges the branch back
	// into the base branch. A merge conflict surfaces as ErrMergeConflict
	// — the loop turns it into needs_human, never a forced push.
	Deliver(ctx context.Context, sessionID string, o DeliverOptions) (DeliverResult, error)

	// Abort cancels a session: the worktree/sandbox is cleaned up, the
	// branch is kept for inspection. Missing sessions are a no-op.
	Abort(ctx context.Context, sessionID string) error
}

// FileWriter is the optional capability the deterministic loop uses to write
// its implementation into the session workspace (and read it back for the
// regression checks). Paths are worktree-relative; document mode keeps using
// the in-document workspace instead.
type FileWriter interface {
	WriteFile(ctx context.Context, sessionID, relPath, content string) error
	ReadFile(ctx context.Context, sessionID, relPath string) (string, error)
}

// RepoSource references a repository without embedding credentials: remote
// URL, local path, local bundle or internal bare repo (gitbroker semantics).
type RepoSource = gitbroker.RepoSource

// FileStat is one changed-file summary of an observation.
type FileStat = gitbroker.FileStat

// Binding is the project ↔ repository ownership record (requirement ① of
// g-agentteams#416).
type Binding struct {
	Project    string     `json:"project"`
	Source     RepoSource `json:"source"`
	BaseBranch string     `json:"baseBranch,omitempty"`
	Protected  []string   `json:"protected,omitempty"`
}

// Job asks the layer to start one requirement's execution (requirement ②).
type Job struct {
	Project       string `json:"project"`
	RequirementID string `json:"requirementId"`
	BaseBranch    string `json:"baseBranch,omitempty"` // fallback: binding / mirror default
	Prompt        string `json:"prompt,omitempty"`     // development instruction for the sandbox runtime
	Runtime       string `json:"runtime,omitempty"`    // worker runtime; empty = deployment default
	// ControllerURL / TokenFile are the harness launch variables
	// (AGENTTEAMS_CONTROLLER_URL / AGENTTEAMS_AUTH_TOKEN_FILE) forwarded
	// to StartSpec in harness mode; credentials stay by reference.
	ControllerURL string `json:"controllerUrl,omitempty"`
	TokenFile     string `json:"tokenFile,omitempty"`
}

// Session is a live or delivered execution session handle. The ID is
// deterministic (the branch name) so it survives restarts through the
// requirement's persisted session record.
type Session struct {
	ID      string `json:"id"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"baseSha"`
	Head    string `json:"head"`
	// Sandbox identifies the run environment backing the session:
	// "worktree" for the built-in deterministic executor, or
	// "harness:<runtime>" when a HarnessAdapter owns development.
	Sandbox string `json:"sandbox,omitempty"`
	// ProcessID / Generation carry the harness runtime identity for
	// recovery semantics (harness-recovery-boundaries): a restart
	// re-registers with a new process id and a bumped generation.
	ProcessID  string `json:"processId,omitempty"`
	Generation int64  `json:"generation,omitempty"`
}

// Observation is the live branch state of a session.
type Observation struct {
	Branch string     `json:"branch"`
	Head   string     `json:"head"`
	Dirty  bool       `json:"dirty"`
	Files  []FileStat `json:"files,omitempty"`
}

// DeliverOptions carries the delivery commit message.
type DeliverOptions struct {
	Message string `json:"message,omitempty"`
}

// DeliverResult reports the merge-back outcome.
type DeliverResult struct {
	Branch      string `json:"branch"`
	MergedInto  string `json:"mergedInto"`
	MergeCommit string `json:"mergeCommit,omitempty"`
}

var (
	// ErrMergeConflict means the branch cannot be merged back into the
	// base cleanly — a human decision is required (guardrail 2).
	ErrMergeConflict = errors.New("exec layer: merge conflict needs a human decision")
	// ErrNotBound means the project has no repository binding.
	ErrNotBound = errors.New("exec layer: project is not bound to a repository")
	// ErrSessionUnknown means the session id does not resolve to a live
	// execution (e.g. the worktree is gone after cleanup).
	ErrSessionUnknown = errors.New("exec layer: unknown execution session")
)

// Layer selection via environment:
//
//	AGENTTEAMS_SOLODEV_EXEC      = embedded (default) | git-sandbox | off
//	AGENTTEAMS_SOLODEV_EXEC_ROOT = filesystem root for mirrors/worktrees (required by git-sandbox)
const (
	EnvName = "AGENTTEAMS_SOLODEV_EXEC"
	EnvRoot = "AGENTTEAMS_SOLODEV_EXEC_ROOT"

	NameEmbedded   = "embedded"
	NameGitSandbox = "git-sandbox"
)

// FromEnv resolves the execution layer from configuration. It returns
// (nil, nil) for "off" and for the empty value — both mean the loop keeps
// its in-document workspace with no layer attached. An explicit
// "embedded" resolves to the Embedded marker (Enabled()==false, same
// fallback semantics). A misconfigured git-sandbox (missing root) is an
// error the caller may downgrade to embedded with a warning.
func FromEnv(name, root string) (Layer, error) {
	switch name {
	case "", "off":
		return nil, nil
	case NameEmbedded:
		return Embedded{}, nil
	case NameGitSandbox:
		if root == "" {
			return nil, fmt.Errorf("%s=%s requires %s", EnvName, NameGitSandbox, EnvRoot)
		}
		return NewGitSandbox(root), nil
	default:
		return nil, fmt.Errorf("unknown %s value %q", EnvName, name)
	}
}

// Embedded is the default execution layer: it takes no work — the loop's
// deterministic example workspace lives inside the state document, exactly
// as before the execution layer existed. Enabled() is false so the engine
// always falls back; it exists so operators can select it explicitly and so
// the interface has a visible zero-dependency implementation.
type Embedded struct{}

func (Embedded) Name() string    { return NameEmbedded }
func (Embedded) Enabled() bool   { return false }
func (Embedded) BindProject(context.Context, Binding) error { return errors.New("embedded layer does not bind repositories") }
func (Embedded) BindingOf(string) (Binding, bool)           { return Binding{}, false }
func (Embedded) Open(context.Context, Job) (Session, error) { return Session{}, errors.New("embedded layer does not execute") }
func (Embedded) Observe(context.Context, string) (Observation, error) { return Observation{}, errors.New("embedded layer does not execute") }
func (Embedded) Deliver(context.Context, string, DeliverOptions) (DeliverResult, error) {
	return DeliverResult{}, errors.New("embedded layer does not execute")
}
func (Embedded) Abort(context.Context, string) error { return nil }
