package solodev

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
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

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

func errorf(status int, format string, args ...any) error {
	return &apiError{Status: status, Message: sprintf(format, args...)}
}

// OSSStore stores the document at enterprise/solo-dev.json using conditional
// writes (If-Match / If-None-Match). Conflicts retry up to StateSaveRetries
// times with bounded backoff before surfacing 409 — never a silent overwrite.
type OSSStore struct {
	OSS oss.StorageClient
}

func (s *OSSStore) Load(ctx context.Context) (*State, error) {
	var lastErr error
	for attempt := 0; attempt < StateLoadRetries; attempt++ {
		meta, err := s.OSS.StatMeta(ctx, StateKey)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return newState(), nil
			}
			return nil, err
		}
		raw, err := s.readBound(ctx, meta.ETag)
		if err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) || errors.Is(err, os.ErrNotExist) {
				lastErr = err
				continue
			}
			return nil, err
		}
		state := newState()
		if err := json.Unmarshal(raw, state); err != nil {
			return nil, err
		}
		state.ensure()
		return state, nil
	}
	return nil, errorf(http.StatusServiceUnavailable, "一人团队状态并发读取，请重试：%v", lastErr)
}

func (s *OSSStore) readBound(ctx context.Context, etag string) ([]byte, error) {
	if rr, ok := s.OSS.(oss.RangeReader); ok {
		rc, err := rr.OpenRange(ctx, StateKey, 0, -1, etag)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, MaxStateDocSize))
	}
	raw, err := s.OSS.GetObject(ctx, StateKey)
	if err != nil {
		return nil, err
	}
	meta, err := s.OSS.StatMeta(ctx, StateKey)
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
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < StateSaveRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
		}
		var perr error
		if current, serr := s.OSS.StatMeta(ctx, StateKey); serr == nil {
			perr = s.OSS.PutObjectIfMatch(ctx, StateKey, raw, current.ETag)
		} else if errors.Is(serr, os.ErrNotExist) {
			perr = s.OSS.PutObjectIfAbsent(ctx, StateKey, raw)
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

// MemoryStore is used when no object storage is configured and in tests.
type MemoryStore struct {
	mu   sync.Mutex
	data []byte
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{} }

func (s *MemoryStore) Load(_ context.Context) (*State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := newState()
	if len(s.data) > 0 {
		if err := json.Unmarshal(s.data, state); err != nil {
			return nil, err
		}
	}
	state.ensure()
	return state, nil
}

func (s *MemoryStore) Save(_ context.Context, state *State) error {
	state.ensure()
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data = raw
	s.mu.Unlock()
	return nil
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
