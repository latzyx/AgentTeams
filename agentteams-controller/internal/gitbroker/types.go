// Package gitbroker is the control-plane adapter for isolated local Git
// development. It owns mirror maintenance, per-execution worktree creation,
// observation, diff and commit operations, and the authoritative v2
// development document model. It never stores credentials: callers pass a
// source that only references credentials.
package gitbroker

import (
	"errors"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// Sentinel errors mapped to HTTP status codes by the server handler.
var (
	ErrInvalidInput      = errors.New("invalid git input")
	ErrProtectedBranch   = errors.New("protected branch denied")
	ErrPathEscape        = errors.New("path escapes worktree")
	ErrForbiddenPath     = errors.New("forbidden path")
	ErrSubmodule         = errors.New("submodule operations are not allowed")
	ErrNothingToCommit   = errors.New("nothing to commit")
	ErrLimitExceeded     = errors.New("repository limit exceeded")
	ErrNotPrepared       = errors.New("execution worktree is not prepared")
	ErrConflict          = errors.New("git state conflict")
	ErrUnsupportedSource = errors.New("unsupported repository source")
	ErrBranchMismatch    = errors.New("worktree branch does not match execution")
)

const (
	BranchPrefix   = "agentteams/"
	DefaultBaseRef = "main"
	FixedAuthor    = "AgentTeams Worker"
	FixedEmail     = "agentteams-worker@agentteams.local"
	MaxCommitMsg   = 2000
	MaxPaths       = 1000
	MaxDiffDefault = 1 << 20
)

var (
	shaRe      = regexp.MustCompile(`^[a-f0-9]{40}$`)
	repoNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	refRe      = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./+-]{0,254}$`)
	pathRe     = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
)

// ValidRepoName reports whether name is a safe Repository CR / mirror name.
func ValidRepoName(name string) bool {
	return repoNameRe.MatchString(name) && !strings.Contains(name, "..")
}

// ValidTaskSegment reports whether s is safe as one filesystem path segment.
func ValidTaskSegment(s string) bool {
	return pathRe.MatchString(s) && s != "." && s != ".."
}

// ValidSHA reports whether s is a full 40-hex object id.
func ValidSHA(s string) bool { return shaRe.MatchString(s) }

// ValidRef reports whether ref is an acceptable git branch/ref name.
func ValidRef(ref string) bool {
	if !refRe.MatchString(ref) || strings.Contains(ref, "..") || strings.HasSuffix(ref, ".") {
		return false
	}
	for _, p := range strings.Split(ref, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") || strings.HasSuffix(p, ".") {
			return false
		}
	}
	return true
}

// ValidTaskBranch enforces the namespace convention
// agentteams/<team>/<mainTaskId>/<executionId>.
func ValidTaskBranch(branch string) bool {
	if !ValidRef(branch) || !strings.HasPrefix(branch, BranchPrefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(branch, BranchPrefix), "/")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if !ValidTaskSegment(p) {
			return false
		}
	}
	return true
}

// TaskBranch builds the canonical branch name for an execution.
func TaskBranch(team, mainTaskID, executionID string) (string, error) {
	if !ValidTaskSegment(team) || !ValidTaskSegment(mainTaskID) || !ValidTaskSegment(executionID) {
		return "", ErrInvalidInput
	}
	branch := BranchPrefix + team + "/" + mainTaskID + "/" + executionID
	if !ValidTaskBranch(branch) {
		return "", ErrInvalidInput
	}
	return branch, nil
}

// IsProtected reports whether branch matches any protected pattern.
func IsProtected(patterns []string, branch string) bool {
	if branch == "main" || branch == "master" || strings.HasPrefix(branch, "release/") || strings.HasPrefix(branch, "agentteams/") {
		// agentteams/* is allowed only as a task branch; never as a base.
		if !strings.HasPrefix(branch, BranchPrefix) {
			return true
		}
	}
	for _, p := range patterns {
		if p == branch {
			return true
		}
		if ok, err := path.Match(p, branch); err == nil && ok {
			return true
		}
	}
	return false
}

// ValidRelPath validates a repository-relative path supplied by a client.
func ValidRelPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.TrimSpace(p) != p || strings.ContainsAny(p, "\\:") {
		return false
	}
	if strings.IndexFunc(p, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0 {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return false
	}
	if path.Clean(p) != p {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// ValidMessage validates a commit message (bounded, no control chars except
// newline and tab).
func ValidMessage(msg string) bool {
	if strings.TrimSpace(msg) == "" || len(msg) > MaxCommitMsg {
		return false
	}
	for _, r := range msg {
		if r == '\n' || r == '\t' || r == '\r' {
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}
