package solodev

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// Store persists the closed-loop state document with optimistic concurrency.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state *State) error
	// WriteSkill persists a distilled SKILL.md into the team skill layer.
	WriteSkill(ctx context.Context, team, name, content string) error
}

// ProjectScope is implemented by stores that keep one state document per
// solo-dev project. For(project) returns a view bound to that project's
// document; the empty project is the legacy default document. Conditional
// writes and 409 conflicts stay scoped to the project's document.
type ProjectScope interface {
	Store
	For(project string) Store
}

// ProjectLister is implemented by stores that can enumerate the solo-dev
// projects that already have a persisted document.
type ProjectLister interface {
	Store
	Projects(ctx context.Context) ([]string, error)
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

func errorf(status int, format string, args ...any) error {
	return &apiError{Status: status, Message: sprintf(format, args...)}
}

// OSSStore stores state documents using conditional writes (If-Match /
// If-None-Match). Conflicts retry up to StateSaveRetries times with bounded
// backoff before surfacing 409 — never a silent overwrite. The zero-value
// project is the legacy single-project document; For binds a view to a
// named project's own document (enterprise/solo-dev/<project>.json).
type OSSStore struct {
	OSS oss.StorageClient

	project string
}

// For returns a store view bound to a project's state document.
func (s *OSSStore) For(project string) Store {
	return &OSSStore{OSS: s.OSS, project: project}
}

// key resolves the state document key of the bound project.
func (s *OSSStore) key() string { return StateKeyFor(s.project) }

// team normalizes the document team for the bound project: named projects
// own their team identity so skills distill into their own layer.
func (s *OSSStore) team(state *State) {
	if s.project != "" && (state.Team == "" || state.Team == DefaultTeam) {
		state.Team = s.project
	}
}

func (s *OSSStore) Load(ctx context.Context) (*State, error) {
	key := s.key()
	var lastErr error
	for attempt := 0; attempt < StateLoadRetries; attempt++ {
		meta, err := s.OSS.StatMeta(ctx, key)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return newStateFor(s.project), nil
			}
			return nil, err
		}
		raw, err := s.readBound(ctx, key, meta.ETag)
		if err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) || errors.Is(err, os.ErrNotExist) {
				lastErr = err
				continue
			}
			return nil, err
		}
		state := newStateFor(s.project)
		if err := json.Unmarshal(raw, state); err != nil {
			return nil, err
		}
		state.ensure()
		s.team(state)
		return state, nil
	}
	return nil, errorf(http.StatusServiceUnavailable, "一人团队状态并发读取，请重试：%v", lastErr)
}

func (s *OSSStore) readBound(ctx context.Context, key, etag string) ([]byte, error) {
	if rr, ok := s.OSS.(oss.RangeReader); ok {
		rc, err := rr.OpenRange(ctx, key, 0, -1, etag)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, MaxStateDocSize))
	}
	raw, err := s.OSS.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	meta, err := s.OSS.StatMeta(ctx, key)
	if err != nil {
		return nil, err
	}
	if meta.ETag != etag {
		return nil, oss.ErrPreconditionFailed
	}
	return raw, nil
}

func (s *OSSStore) Save(ctx context.Context, state *State) error {
	state.ensure()
	s.team(state)
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	key := s.key()
	var lastErr error
	for attempt := 0; attempt < StateSaveRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
		}
		var perr error
		if current, serr := s.OSS.StatMeta(ctx, key); serr == nil {
			perr = s.OSS.PutObjectIfMatch(ctx, key, raw, current.ETag)
		} else if errors.Is(serr, os.ErrNotExist) {
			perr = s.OSS.PutObjectIfAbsent(ctx, key, raw)
		} else {
			return serr
		}
		if perr == nil {
			return nil
		}
		if errors.Is(perr, oss.ErrPreconditionFailed) {
			lastErr = perr
			continue
		}
		if errors.Is(perr, oss.ErrConditionalUnsupported) {
			return errorf(http.StatusInternalServerError, "对象存储不支持条件写入")
		}
		return perr
	}
	return errorf(http.StatusConflict, "一人团队状态已被并发修改，请刷新后重试：%v", lastErr)
}

// Projects lists named projects that already have a persisted document,
// derived from the keys under enterprise/solo-dev/. The legacy default
// document (enterprise/solo-dev.json) sits outside that root and is not
// listed.
func (s *OSSStore) Projects(ctx context.Context) ([]string, error) {
	names, err := s.OSS.ListObjects(ctx, ProjectsRoot)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, n := range names {
		name := strings.TrimSuffix(strings.TrimPrefix(n, ProjectsRoot), ".json")
		if name == "" || !strings.HasSuffix(n, ".json") || ValidateProject(name) != nil {
			continue
		}
		out = append(out, name)
	}
	return out, nil
}

// MemoryStore is used when no object storage is configured and in tests.
// Documents are keyed by project; views created through For share the same
// backing map, so all views see each other's writes.
type MemoryStore struct {
	shared  *memoryData
	project string
}

type memoryData struct {
	mu   sync.Mutex
	data map[string][]byte
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{shared: &memoryData{data: map[string][]byte{}}}
}

// For returns a store view bound to a project's state document, sharing the
// backing data with the receiver.
func (s *MemoryStore) For(project string) Store {
	if s.shared == nil {
		s.shared = &memoryData{data: map[string][]byte{}}
	}
	return &MemoryStore{shared: s.shared, project: project}
}

func (s *MemoryStore) Load(_ context.Context) (*State, error) {
	state := newStateFor(s.project)
	s.shared.mu.Lock()
	raw := s.shared.data[s.project]
	s.shared.mu.Unlock()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, state); err != nil {
			return nil, err
		}
	}
	state.ensure()
	if s.project != "" && (state.Team == "" || state.Team == DefaultTeam) {
		state.Team = s.project
	}
	return state, nil
}

func (s *MemoryStore) Save(_ context.Context, state *State) error {
	state.ensure()
	if s.project != "" && (state.Team == "" || state.Team == DefaultTeam) {
		state.Team = s.project
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	s.shared.mu.Lock()
	s.shared.data[s.project] = raw
	s.shared.mu.Unlock()
	return nil
}

// Projects lists named projects that have a persisted document.
func (s *MemoryStore) Projects(_ context.Context) ([]string, error) {
	s.shared.mu.Lock()
	defer s.shared.mu.Unlock()
	out := []string{}
	for p := range s.shared.data {
		if p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// WriteSkill writes a distilled SKILL.md to either the team skill layer
// (scope=<team>) or the deployment-wide shared layer (scope="global").
func (s *OSSStore) WriteSkill(ctx context.Context, scope, name, content string) error {
	if err := validateSkillName(name); err != nil {
		return err
	}
	if s.OSS == nil {
		return nil
	}
	key := "agents/global/skills/" + name + "/SKILL.md"
	if scope != "" && scope != "global" {
		key = "teams/" + scope + "/skills/" + name + "/SKILL.md"
	}
	return s.OSS.PutObject(ctx, key, []byte(content))
}

// WriteSkill is a no-op for MemoryStore: skill content is stored inside the
// state document by the engine (see setWorkspaceFile in distillSkill).
func (s *MemoryStore) WriteSkill(ctx context.Context, scope, name, content string) error {
	return validateSkillName(name)
}
