package gitbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RepoSource is a credential-free description of a repository origin.
type RepoSource struct {
	Kind string
	URL  string
	Path string
}

// Limits bounds mirror and diff sizes.
type Limits struct {
	MaxMirrorBytes int64
	MaxRepoBytes   int64
	MaxDiffBytes   int64
}

// RepoConfig is the broker's view of a registered Repository.
type RepoConfig struct {
	Name              string
	Source            RepoSource
	DefaultBranch     string
	ProtectedBranches []string
	Limits            Limits
}

// ProbeResult is returned by source reachability probes.
type ProbeResult struct {
	Reachable     bool
	DefaultBranch string
	HeadSHA       string
	LastFetchAt   string
}

// ResolvedMirror describes a ready-to-use bare mirror.
type ResolvedMirror struct {
	MirrorDir     string
	DefaultBranch string
	HeadSHA       string
}

// Observation is the live state of a worktree.
type Observation struct {
	Branch  string         `json:"branch"`
	HeadSHA string         `json:"headSha"`
	Dirty   bool           `json:"dirty"`
	Commits []CommitRecord `json:"commits"`
	Files   []FileStat     `json:"files"`
}

// FileStat is one changed file summary.
type FileStat struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Binary    bool   `json:"binary,omitempty"`
}

// DiffResult is the bounded unified diff plus file summaries.
type DiffResult struct {
	BaseSHA   string     `json:"baseSha"`
	HeadSHA   string     `json:"headSha"`
	Files     []FileStat `json:"files"`
	Diff      string     `json:"diff"`
	Truncated bool       `json:"truncated"`
}

// Broker performs git operations under a bounded local root.
type Broker struct {
	root   string
	runner Runner
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
}

// New creates a Broker using the real git binary.
func New(root string) *Broker {
	return NewWithRunner(root, ExecRunner{})
}

// NewWithRunner creates a Broker with an injected runner (tests).
func NewWithRunner(root string, r Runner) *Broker {
	if r == nil {
		r = ExecRunner{}
	}
	return &Broker{root: filepath.Clean(root), runner: r, locks: map[string]*sync.Mutex{}}
}

// Root returns the broker's working root.
func (b *Broker) Root() string { return b.root }

func (b *Broker) lockFor(key string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		b.locks[key] = l
	}
	return l
}

func (b *Broker) withLock(key string, fn func() error) error {
	l := b.lockFor(key)
	l.Lock()
	defer l.Unlock()
	return fn()
}

// MirrorPath returns the bare mirror directory for a repository name.
func (b *Broker) MirrorPath(name string) string {
	return filepath.Join(b.root, "mirrors", name+".git")
}

// WorktreePath returns the deterministic per-execution worktree directory.
func (b *Broker) WorktreePath(taskID, executionID, repo string) (string, error) {
	if !ValidRepoName(repo) || !ValidTaskSegment(taskID) || !ValidTaskSegment(executionID) {
		return "", ErrInvalidInput
	}
	wt := filepath.Join(b.root, "worktrees", taskID, executionID, repo)
	rel, err := filepath.Rel(b.root, wt)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrPathEscape
	}
	return wt, nil
}

func safeEnv() []string {
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=" + FixedAuthor,
		"GIT_AUTHOR_EMAIL=" + FixedEmail,
		"GIT_COMMITTER_NAME=" + FixedAuthor,
		"GIT_COMMITTER_EMAIL=" + FixedEmail,
		"LC_ALL=C",
	}
}

func gitPrefixArgs() []string {
	return []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "commit.gpgsign=false",
		"-c", "core.autocrlf=false",
		"-c", "core.fsmonitor=false",
		"-c", "advice.detachedHead=false",
	}
}

func (b *Broker) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	full := append(gitPrefixArgs(), args...)
	out, errb, err := b.runner.Run(ctx, dir, safeEnv(), full...)
	if err != nil {
		return out, fmt.Errorf("%w: git %s: %s", ErrInvalidInput, firstArg(args), sanitizeGitError(errb, err))
	}
	return out, nil
}

func (b *Broker) gitRaw(ctx context.Context, dir string, args ...string) ([]byte, []byte, error) {
	full := append(gitPrefixArgs(), args...)
	return b.runner.Run(ctx, dir, safeEnv(), full...)
}

func firstArg(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return "command"
}

func sanitizeGitError(stderr []byte, err error) string {
	msg := strings.TrimSpace(string(stderr))
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if len(msg) > 300 {
		msg = msg[len(msg)-300:]
	}
	msg = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 32 {
			return -1
		}
		return r
	}, msg)
	// Never echo URL credentials.
	if i := strings.Index(msg, "://"); i >= 0 {
		if j := strings.Index(msg[i+3:], "@"); j >= 0 && j < 128 {
			msg = msg[:i+3] + "***" + msg[i+3+j+1:]
		}
	}
	return msg
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func (b *Broker) gitExit(ctx context.Context, dir string, args ...string) (int, []byte, error) {
	out, _, err := b.gitRaw(ctx, dir, args...)
	if err == nil {
		return 0, out, nil
	}
	if code := exitCode(err); code >= 0 {
		return code, out, nil
	}
	return -1, out, fmt.Errorf("git %s: %w", firstArg(args), err)
}

// ValidateSource validates a source descriptor without touching the filesystem.
func ValidateSource(src RepoSource) error {
	switch src.Kind {
	case "remote":
		u, err := url.Parse(src.URL)
		if err != nil || src.URL == "" || len(src.URL) > 2048 {
			return fmt.Errorf("%w: invalid repository url", ErrInvalidInput)
		}
		switch u.Scheme {
		case "https", "http", "ssh", "git":
		default:
			// scp-like git@host:path
			if !(strings.Contains(src.URL, "@") && strings.Contains(src.URL, ":")) {
				return fmt.Errorf("%w: unsupported repository url scheme", ErrInvalidInput)
			}
		}
		if u.Scheme != "" && u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				return fmt.Errorf("%w: credentials must be referenced via authRef, not embedded in url", ErrInvalidInput)
			}
			return fmt.Errorf("%w: credentials must be referenced via authRef, not embedded in url", ErrInvalidInput)
		}
		if strings.IndexFunc(src.URL, func(r rune) bool { return r < 32 }) >= 0 {
			return fmt.Errorf("%w: invalid repository url", ErrInvalidInput)
		}
		return nil
	case "local-path", "local-import", "internal-bare":
		if src.Path == "" || len(src.Path) > 2048 || !filepath.IsAbs(src.Path) {
			return fmt.Errorf("%w: %s requires an absolute path", ErrInvalidInput, src.Kind)
		}
		if strings.IndexFunc(src.Path, func(r rune) bool { return r < 32 }) >= 0 {
			return fmt.Errorf("%w: invalid repository path", ErrInvalidInput)
		}
		return nil
	default:
		return fmt.Errorf("%w: source kind %q", ErrUnsupportedSource, src.Kind)
	}
}

// Probe checks source reachability and resolves the default branch head.
func (b *Broker) Probe(ctx context.Context, cfg RepoConfig) (ProbeResult, error) {
	if err := ValidateSource(cfg.Source); err != nil {
		return ProbeResult{}, err
	}
	if cfg.DefaultBranch != "" && !ValidRef(cfg.DefaultBranch) {
		return ProbeResult{}, fmt.Errorf("%w: invalid default branch", ErrInvalidInput)
	}
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res := ProbeResult{LastFetchAt: time.Now().UTC().Format(time.RFC3339)}
	switch cfg.Source.Kind {
	case "remote":
		out, errb, err := b.gitRaw(pctx, "", "ls-remote", "--symref", cfg.Source.URL, "HEAD", "refs/heads/*")
		if err != nil {
			return res, fmt.Errorf("%w: repository unreachable: %s", ErrInvalidInput, sanitizeGitError(errb, err))
		}
		defaultBranch, head := parseLSRemote(out)
		if head == "" {
			// Empty repository or only branches without HEAD.
			out2, errb2, err2 := b.gitRaw(pctx, "", "ls-remote", "--heads", cfg.Source.URL)
			if err2 != nil {
				return res, fmt.Errorf("%w: repository unreachable: %s", ErrInvalidInput, sanitizeGitError(errb2, err2))
			}
			if sha, ref := firstHead(out2); sha != "" {
				head, defaultBranch = sha, strings.TrimPrefix(ref, "refs/heads/")
			}
		}
		if head == "" {
			return res, fmt.Errorf("%w: repository has no commits", ErrInvalidInput)
		}
		if cfg.DefaultBranch != "" {
			if sha := lookupRemoteBranch(out, cfg.DefaultBranch); sha != "" {
				defaultBranch, head = cfg.DefaultBranch, sha
			}
		}
		if defaultBranch == "" {
			defaultBranch = DefaultBaseRef
		}
		res.Reachable, res.DefaultBranch, res.HeadSHA = true, defaultBranch, head
		return res, nil
	case "local-path", "internal-bare":
		if err := b.probeLocal(pctx, cfg.Source.Path); err != nil {
			return res, err
		}
		head, branch, err := b.localHead(pctx, cfg.Source.Path)
		if err != nil {
			return res, err
		}
		if cfg.DefaultBranch != "" {
			if sha, ok := b.localRef(pctx, cfg.Source.Path, cfg.DefaultBranch); ok {
				branch, head = cfg.DefaultBranch, sha
			}
		}
		if branch == "" {
			branch = DefaultBaseRef
		}
		res.Reachable, res.DefaultBranch, res.HeadSHA = true, branch, head
		return res, nil
	case "local-import":
		st, err := os.Stat(cfg.Source.Path)
		if err != nil || st.IsDir() {
			return res, fmt.Errorf("%w: bundle not found", ErrInvalidInput)
		}
		out, errb, err := b.gitRaw(pctx, "", "bundle", "list-heads", cfg.Source.Path)
		if err != nil {
			return res, fmt.Errorf("%w: invalid git bundle: %s", ErrInvalidInput, sanitizeGitError(errb, err))
		}
		var head, branch string
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			parts := strings.Fields(line)
			if len(parts) != 2 || !ValidSHA(parts[0]) {
				continue
			}
			ref := parts[1]
			if !strings.HasPrefix(ref, "refs/heads/") {
				continue
			}
			name := strings.TrimPrefix(ref, "refs/heads/")
			if cfg.DefaultBranch != "" && name == cfg.DefaultBranch {
				head, branch = parts[0], name
				break
			}
			if head == "" || name == DefaultBaseRef {
				head, branch = parts[0], name
			}
		}
		if head == "" {
			return res, fmt.Errorf("%w: bundle has no heads", ErrInvalidInput)
		}
		if cfg.DefaultBranch != "" {
			branch = cfg.DefaultBranch
		}
		res.Reachable, res.DefaultBranch, res.HeadSHA = true, branch, head
		return res, nil
	}
	return res, ErrUnsupportedSource
}

func parseLSRemote(out []byte) (defaultBranch, head string) {
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "ref: refs/heads/") {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[2] == "HEAD" {
				defaultBranch = strings.TrimPrefix(fields[1], "refs/heads/")
			}
			continue
		}
		parts := strings.Fields(line)
		if len(parts) == 2 && parts[1] == "HEAD" && ValidSHA(parts[0]) {
			head = parts[0]
		}
	}
	return defaultBranch, head
}

func lookupRemoteBranch(out []byte, branch string) string {
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Fields(strings.TrimRight(line, "\r"))
		if len(parts) == 2 && parts[1] == "refs/heads/"+branch && ValidSHA(parts[0]) {
			return parts[0]
		}
	}
	return ""
}

func firstHead(out []byte) (sha, ref string) {
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Fields(strings.TrimRight(line, "\r"))
		if len(parts) == 2 && ValidSHA(parts[0]) && strings.HasPrefix(parts[1], "refs/heads/") {
			return parts[0], parts[1]
		}
	}
	return "", ""
}

func (b *Broker) probeLocal(ctx context.Context, dir string) error {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("%w: local repository path not found", ErrInvalidInput)
	}
	out, errb, err := b.gitRaw(ctx, dir, "rev-parse", "--git-dir")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return fmt.Errorf("%w: not a git repository: %s", ErrInvalidInput, sanitizeGitError(errb, err))
	}
	return nil
}

func (b *Broker) localHead(ctx context.Context, dir string) (sha, branch string, err error) {
	out, errb, err := b.gitRaw(ctx, dir, "rev-parse", "HEAD")
	if err != nil || !ValidSHA(strings.TrimSpace(string(out))) {
		return "", "", fmt.Errorf("%w: repository has no HEAD commit: %s", ErrInvalidInput, sanitizeGitError(errb, err))
	}
	sha = strings.TrimSpace(string(out))
	out, _, _ = b.gitRaw(ctx, dir, "symbolic-ref", "--short", "HEAD")
	branch = strings.TrimSpace(string(out))
	if branch == "" || branch == "HEAD" {
		branch = DefaultBaseRef
	}
	return sha, branch, nil
}

func (b *Broker) localRef(ctx context.Context, dir, ref string) (string, bool) {
	for _, cand := range []string{"refs/heads/" + ref, ref} {
		out, _, err := b.gitRaw(ctx, dir, "rev-parse", "--verify", "--quiet", cand+"^{commit}")
		if err == nil && ValidSHA(strings.TrimSpace(string(out))) {
			return strings.TrimSpace(string(out)), true
		}
	}
	return "", false
}

// EnsureMirror creates or refreshes the bare mirror for cfg.
func (b *Broker) EnsureMirror(ctx context.Context, cfg RepoConfig) (ResolvedMirror, error) {
	if !ValidRepoName(cfg.Name) {
		return ResolvedMirror{}, fmt.Errorf("%w: invalid repository name", ErrInvalidInput)
	}
	if err := ValidateSource(cfg.Source); err != nil {
		return ResolvedMirror{}, err
	}
	var res ResolvedMirror
	err := b.withLock("mirror:"+cfg.Name, func() error {
		if err := os.MkdirAll(filepath.Join(b.root, "mirrors"), 0o755); err != nil {
			return fmt.Errorf("%w: create mirror root: %v", ErrInvalidInput, err)
		}
		mirror := b.MirrorPath(cfg.Name)
		created := false
		if st, err := os.Stat(mirror); err == nil {
			if !st.IsDir() {
				return fmt.Errorf("%w: mirror path occupied", ErrConflict)
			}
		} else if os.IsNotExist(err) {
			created = true
		} else {
			return err
		}
		switch cfg.Source.Kind {
		case "remote":
			if created {
				if _, err := b.git(ctx, "", "clone", "--mirror", "--no-hardlinks", cfg.Source.URL, mirror); err != nil {
					_ = os.RemoveAll(mirror)
					return fmt.Errorf("clone repository: %w", err)
				}
			} else {
				_, _, _ = b.gitRaw(ctx, mirror, "remote", "set-url", "origin", cfg.Source.URL)
				if _, err := b.git(ctx, mirror, "fetch", "--tags", "origin"); err != nil {
					return fmt.Errorf("fetch repository: %w", err)
				}
			}
		case "local-path", "internal-bare":
			if err := b.probeLocal(ctx, cfg.Source.Path); err != nil {
				return err
			}
			if created {
				if _, err := b.git(ctx, "", "clone", "--mirror", "--no-hardlinks", cfg.Source.Path, mirror); err != nil {
					_ = os.RemoveAll(mirror)
					return fmt.Errorf("clone repository: %w", err)
				}
			} else {
				if _, err := b.git(ctx, mirror, "fetch", "origin"); err != nil {
					return fmt.Errorf("fetch repository: %w", err)
				}
			}
		case "local-import":
			st, err := os.Stat(cfg.Source.Path)
			if err != nil || st.IsDir() {
				return fmt.Errorf("%w: bundle not found", ErrInvalidInput)
			}
			if created {
				if _, err := b.git(ctx, "", "clone", "--mirror", cfg.Source.Path, mirror); err != nil {
					_ = os.RemoveAll(mirror)
					return fmt.Errorf("import bundle: %w", err)
				}
			} else {
				if _, err := b.git(ctx, mirror, "fetch", cfg.Source.Path, "+refs/heads/*:refs/heads/*"); err != nil {
					return fmt.Errorf("import bundle: %w", err)
				}
			}
		}
		if cfg.Limits.MaxMirrorBytes > 0 {
			size, err := dirSize(mirror)
			if err != nil {
				return err
			}
			if size > cfg.Limits.MaxMirrorBytes {
				if created {
					_ = os.RemoveAll(mirror)
				}
				return fmt.Errorf("%w: mirror size %d exceeds maxMirrorBytes %d", ErrLimitExceeded, size, cfg.Limits.MaxMirrorBytes)
			}
		}
		defaultBranch := cfg.DefaultBranch
		if defaultBranch == "" {
			out, _, err := b.gitRaw(ctx, mirror, "symbolic-ref", "--short", "HEAD")
			if err == nil {
				defaultBranch = strings.TrimSpace(string(out))
			}
		}
		if defaultBranch == "" {
			defaultBranch = DefaultBaseRef
		}
		sha, ok := b.localRef(ctx, mirror, defaultBranch)
		if !ok {
			return fmt.Errorf("%w: default branch %q not found", ErrInvalidInput, defaultBranch)
		}
		res = ResolvedMirror{MirrorDir: mirror, DefaultBranch: defaultBranch, HeadSHA: sha}
		return nil
	})
	return res, err
}

// ResolveBase resolves a base ref to a commit in the mirror.
func (b *Broker) ResolveBase(ctx context.Context, mirrorDir, ref string) (string, error) {
	if !ValidRef(ref) {
		return "", fmt.Errorf("%w: invalid base ref", ErrInvalidInput)
	}
	if sha, ok := b.localRef(ctx, mirrorDir, ref); ok {
		return sha, nil
	}
	return "", fmt.Errorf("%w: base ref %q not found", ErrInvalidInput, ref)
}

func dirSize(root string) (int64, error) {
	var total int64
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// PrepareRequest asks the broker to create or reuse an execution worktree.
type PrepareRequest struct {
	MirrorDir string
	Worktree  string
	Branch    string
	BaseSHA   string
	Protected []string
}

// Prepare creates (or returns) an isolated worktree + branch for an execution.
func (b *Broker) Prepare(ctx context.Context, req PrepareRequest) (string, error) {
	if IsProtected(req.Protected, req.Branch) {
		return "", fmt.Errorf("%w: %s", ErrProtectedBranch, req.Branch)
	}
	if !ValidTaskBranch(req.Branch) {
		return "", fmt.Errorf("%w: branch must follow agentteams/<team>/<task>/<exec>", ErrInvalidInput)
	}
	if !ValidSHA(req.BaseSHA) {
		return "", fmt.Errorf("%w: invalid base sha", ErrInvalidInput)
	}
	if req.Worktree == "" || !filepath.IsAbs(req.Worktree) || req.MirrorDir == "" {
		return "", fmt.Errorf("%w: invalid worktree path", ErrInvalidInput)
	}
	rel, err := filepath.Rel(b.root, req.Worktree)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: worktree outside broker root", ErrPathEscape)
	}
	var head string
	err = b.withLock("mirror:"+filepath.Clean(req.MirrorDir), func() error {
		if st, err := os.Stat(req.Worktree); err == nil {
			if !st.IsDir() {
				return fmt.Errorf("%w: worktree path occupied", ErrConflict)
			}
			branch, berr := b.currentBranch(ctx, req.Worktree)
			if berr != nil {
				return fmt.Errorf("%w: worktree path occupied", ErrConflict)
			}
			if branch != req.Branch {
				return fmt.Errorf("%w: existing worktree has branch %s", ErrConflict, branch)
			}
			h, herr := b.headSHA(ctx, req.Worktree)
			if herr != nil {
				return herr
			}
			head = h
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(req.Worktree), 0o755); err != nil {
			return err
		}
		_, _, _ = b.gitRaw(ctx, req.MirrorDir, "worktree", "prune")
		exists := false
		code, _, err := b.gitExit(ctx, req.MirrorDir, "show-ref", "--verify", "--quiet", "refs/heads/"+req.Branch)
		if err != nil {
			return err
		}
		if code == 0 {
			exists = true
		} else if code != 1 {
			return fmt.Errorf("%w: cannot inspect branch ref", ErrInvalidInput)
		}
		if exists {
			if _, err := b.git(ctx, req.MirrorDir, "worktree", "add", req.Worktree, req.Branch); err != nil {
				return fmt.Errorf("worktree add: %w", err)
			}
		} else {
			if _, err := b.git(ctx, req.MirrorDir, "worktree", "add", "-b", req.Branch, req.Worktree, req.BaseSHA); err != nil {
				return fmt.Errorf("worktree add: %w", err)
			}
		}
		h, herr := b.headSHA(ctx, req.Worktree)
		if herr != nil {
			return herr
		}
		head = h
		return nil
	})
	return head, err
}

func (b *Broker) currentBranch(ctx context.Context, dir string) (string, error) {
	out, _, err := b.gitRaw(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" || branch == "HEAD" {
		return "", fmt.Errorf("%w: detached or invalid worktree", ErrConflict)
	}
	return branch, nil
}

func (b *Broker) headSHA(ctx context.Context, dir string) (string, error) {
	out, errb, err := b.gitRaw(ctx, dir, "rev-parse", "HEAD")
	if err != nil || !ValidSHA(strings.TrimSpace(string(out))) {
		return "", fmt.Errorf("%w: cannot resolve HEAD: %s", ErrInvalidInput, sanitizeGitError(errb, err))
	}
	return strings.TrimSpace(string(out)), nil
}

// Observe reports the live branch/head/dirty/commits/files of a worktree.
func (b *Broker) Observe(ctx context.Context, worktree, baseSHA string) (Observation, error) {
	st, err := os.Stat(worktree)
	if err != nil || !st.IsDir() {
		return Observation{}, ErrNotPrepared
	}
	branch, err := b.currentBranch(ctx, worktree)
	if err != nil {
		return Observation{}, fmt.Errorf("%w: %v", ErrNotPrepared, err)
	}
	head, err := b.headSHA(ctx, worktree)
	if err != nil {
		return Observation{}, err
	}
	obs := Observation{Branch: branch, HeadSHA: head, Commits: []CommitRecord{}, Files: []FileStat{}}
	out, _, _ := b.gitRaw(ctx, worktree, "status", "--porcelain=v1", "-z", "--untracked-files=normal")
	obs.Dirty = len(bytes.TrimRight(out, "\x00")) > 0
	if ValidSHA(baseSHA) {
		commits, _ := b.logRange(ctx, worktree, baseSHA)
		obs.Commits = commits
		files, _ := b.numstatRange(ctx, worktree, baseSHA+"...HEAD")
		obs.Files = files
	}
	return obs, nil
}

func (b *Broker) logRange(ctx context.Context, dir, baseSHA string) ([]CommitRecord, error) {
	out, _, err := b.gitRaw(ctx, dir, "log", "--format=%H%x1f%an%x1f%aI%x1f%s%x1e", "-n", "50", baseSHA+"..HEAD")
	if err != nil {
		return nil, err
	}
	out = bytes.TrimRight(out, "\x1e\x00\n")
	var commits []CommitRecord
	if len(bytes.TrimSpace(out)) == 0 {
		return []CommitRecord{}, nil
	}
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if rec == "" {
			continue
		}
		parts := strings.Split(rec, "\x1f")
		if len(parts) != 4 || !ValidSHA(parts[0]) {
			continue
		}
		commits = append(commits, CommitRecord{SHA: parts[0], Author: parts[1], At: parts[2], Message: parts[3]})
	}
	if commits == nil {
		commits = []CommitRecord{}
	}
	return commits, nil
}

func parseNumstat(out []byte, limit int) []FileStat {
	files := []FileStat{}
	for _, rec := range bytes.Split([]byte(strings.TrimRight(string(out), "\x00")), []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		parts := strings.SplitN(string(rec), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		// Some git versions keep a newline before numstat entries when not -z.
		addPart := strings.TrimLeft(parts[0], "\n")
		delPart := strings.TrimLeft(parts[1], "\n")
		stat := FileStat{Path: parts[2]}
		if addPart == "-" || delPart == "-" {
			stat.Binary = true
		} else {
			stat.Additions, _ = strconv.Atoi(addPart)
			stat.Deletions, _ = strconv.Atoi(delPart)
		}
		files = append(files, stat)
		if limit > 0 && len(files) >= limit {
			break
		}
	}
	return files
}

func (b *Broker) numstatRange(ctx context.Context, dir, revRange string) ([]FileStat, error) {
	out, _, err := b.gitRaw(ctx, dir, "diff", "--numstat", "-z", "--no-renames", "--no-ext-diff", revRange)
	if err != nil {
		return nil, err
	}
	return parseNumstat(out, 512), nil
}

// Diff returns a bounded unified diff of base...HEAD plus file stats.
func (b *Broker) Diff(ctx context.Context, worktree, baseSHA string, maxBytes int) (DiffResult, error) {
	st, err := os.Stat(worktree)
	if err != nil || !st.IsDir() {
		return DiffResult{}, ErrNotPrepared
	}
	head, err := b.headSHA(ctx, worktree)
	if err != nil {
		return DiffResult{}, err
	}
	if !ValidSHA(baseSHA) {
		return DiffResult{}, fmt.Errorf("%w: invalid base sha", ErrInvalidInput)
	}
	if maxBytes <= 0 {
		maxBytes = MaxDiffDefault
	}
	if maxBytes > 4<<20 {
		maxBytes = 4 << 20
	}
	files, _ := b.numstatRange(ctx, worktree, baseSHA+"...HEAD")
	args := append(gitPrefixArgs(), "diff", "--no-color", "--no-ext-diff", "--no-renames", "--unified=3", baseSHA+"...HEAD")
	out, truncated, errb, err := b.runner.RunLimited(ctx, worktree, safeEnv(), maxBytes, args...)
	if err != nil {
		return DiffResult{}, fmt.Errorf("%w: git diff: %s", ErrInvalidInput, sanitizeGitError(errb, err))
	}
	if files == nil {
		files = []FileStat{}
	}
	return DiffResult{BaseSHA: baseSHA, HeadSHA: head, Files: files, Diff: string(out), Truncated: truncated}, nil
}

// Commit validates paths and creates a commit with a fixed identity and hooks
// disabled. expectedBranch, when set, must match the worktree's branch.
func (b *Broker) Commit(ctx context.Context, worktree, expectedBranch, message string, paths []string, protected []string) (CommitRecord, error) {
	st, err := os.Stat(worktree)
	if err != nil || !st.IsDir() {
		return CommitRecord{}, ErrNotPrepared
	}
	if !ValidMessage(message) {
		return CommitRecord{}, fmt.Errorf("%w: commit message must be 1..%d bytes with no control characters", ErrInvalidInput, MaxCommitMsg)
	}
	if len(paths) > MaxPaths {
		return CommitRecord{}, fmt.Errorf("%w: too many paths", ErrInvalidInput)
	}
	var rec CommitRecord
	err = b.withLock("worktree:"+filepath.Clean(worktree), func() error {
		branch, err := b.currentBranch(ctx, worktree)
		if err != nil {
			return err
		}
		if expectedBranch == "" || branch != expectedBranch {
			return fmt.Errorf("%w: worktree branch %q", ErrBranchMismatch, branch)
		}
		if !ValidTaskBranch(branch) {
			return fmt.Errorf("%w: only task branches may commit", ErrProtectedBranch)
		}
		if IsProtected(protected, branch) {
			return fmt.Errorf("%w: %s", ErrProtectedBranch, branch)
		}
		wtReal, err := filepath.EvalSymlinks(worktree)
		if err != nil {
			return fmt.Errorf("%w: worktree path unavailable", ErrNotPrepared)
		}
		cleanPaths := make([]string, 0, len(paths))
		seen := map[string]bool{}
		for _, p := range paths {
			if !ValidRelPath(p) {
				return fmt.Errorf("%w: %q", ErrForbiddenPath, p)
			}
			if p == ".gitmodules" || strings.HasSuffix(p, "/.gitmodules") {
				return fmt.Errorf("%w: .gitmodules", ErrForbiddenPath)
			}
			if !seen[p] {
				seen[p] = true
				cleanPaths = append(cleanPaths, p)
			}
		}
		if len(cleanPaths) == 0 {
			out, err := b.git(ctx, worktree, "ls-files", "-m", "-d", "-o", "--exclude-standard", "-z")
			if err != nil {
				return err
			}
			for _, rec := range bytes.Split(bytes.TrimRight(out, "\x00"), []byte{0}) {
				if len(rec) == 0 {
					continue
				}
				p := string(rec)
				if !ValidRelPath(p) {
					return fmt.Errorf("%w: %q", ErrForbiddenPath, p)
				}
				if p == ".gitmodules" || strings.HasSuffix(p, "/.gitmodules") {
					return fmt.Errorf("%w: .gitmodules", ErrForbiddenPath)
				}
				if !seen[p] {
					seen[p] = true
					cleanPaths = append(cleanPaths, p)
				}
			}
			if len(cleanPaths) == 0 {
				return ErrNothingToCommit
			}
			if len(cleanPaths) > MaxPaths {
				return fmt.Errorf("%w: too many changed paths", ErrInvalidInput)
			}
		}
		for _, p := range cleanPaths {
			if err := ensureInsideWorktree(worktree, wtReal, p); err != nil {
				return err
			}
		}
		addArgs := []string{"add", "-A", "--"}
		if len(paths) == 0 {
			addArgs = []string{"add", "-A", "--", "."}
		} else {
			addArgs = append(addArgs, cleanPaths...)
		}
		if _, err := b.git(ctx, worktree, addArgs...); err != nil {
			return err
		}
		raw, _, rerr := b.gitRaw(ctx, worktree, "diff", "--cached", "--raw")
		if rerr == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if !strings.HasPrefix(line, ":") {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) >= 2 && (fields[1] == "160000" || fields[0] == ":160000") {
					_, _, _ = b.gitRaw(ctx, worktree, "reset", "-q", "--", ".")
					return ErrSubmodule
				}
				if len(fields) >= 2 && (strings.HasPrefix(fields[0], ":160000") || fields[1] == "160000") {
					_, _, _ = b.gitRaw(ctx, worktree, "reset", "-q", "--", ".")
					return ErrSubmodule
				}
			}
		}
		code, _, err := b.gitExit(ctx, worktree, "diff", "--cached", "--quiet")
		if err != nil {
			return err
		}
		if code == 0 {
			return ErrNothingToCommit
		}
		if code != 1 {
			return fmt.Errorf("%w: cannot inspect staged changes", ErrInvalidInput)
		}
		if _, err := b.git(ctx, worktree, "commit", "--no-verify", "--no-gpg-sign", "-m", message); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		sha, err := b.headSHA(ctx, worktree)
		if err != nil {
			return err
		}
		rec = CommitRecord{SHA: sha, Message: strings.TrimSpace(message), Author: FixedAuthor, At: time.Now().UTC().Format(time.RFC3339)}
		return nil
	})
	return rec, err
}

func inside(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// ensureInsideWorktree rejects paths whose parent chain or target symlink
// resolves outside the worktree, `.git` paths, and nested repositories.
func ensureInsideWorktree(worktree, wtReal, rel string) error {
	if !ValidRelPath(rel) {
		return fmt.Errorf("%w: %q", ErrForbiddenPath, rel)
	}
	target := filepath.Join(worktree, filepath.FromSlash(rel))
	// Check every ancestor that exists.
	cur := worktree
	parts := strings.Split(rel, "/")
	for i := 0; i < len(parts); i++ {
		cur = filepath.Join(cur, parts[i])
		st, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				break
			}
			return fmt.Errorf("%w: %v", ErrPathEscape, err)
		}
		if st.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil || !inside(wtReal, real) {
				return fmt.Errorf("%w: symlink %q", ErrPathEscape, rel)
			}
			if cur == target && real != "" {
				// A symlink pointing inside is still recorded as a symlink;
				// allowed as long as it does not escape.
				continue
			}
			continue
		}
		if i < len(parts)-1 && !st.IsDir() {
			return fmt.Errorf("%w: %q traverses a non-directory", ErrForbiddenPath, rel)
		}
		if i == len(parts)-1 {
			if st.IsDir() {
				if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
					return ErrSubmodule
				}
			}
		}
	}
	// Reject a symlink whose final target escapes (broken links fail closed).
	if st, err := os.Lstat(target); err == nil && st.Mode()&os.ModeSymlink != 0 {
		real, err := filepath.EvalSymlinks(target)
		if err != nil || !inside(wtReal, real) {
			return fmt.Errorf("%w: symlink %q", ErrPathEscape, rel)
		}
	}
	parent := filepath.Dir(target)
	if realParent, err := filepath.EvalSymlinks(parent); err == nil {
		if !inside(wtReal, realParent) {
			return fmt.Errorf("%w: path %q", ErrPathEscape, rel)
		}
	}
	_ = path.Clean(rel)
	return nil
}
