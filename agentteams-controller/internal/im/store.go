package im

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const (
	stateKey         = "im/state.json"
	secretPrefix     = "im/secrets/"
	maxStateDocSize  = 8 << 20
	stateLoadRetries = 5
	maxRoomBindings  = 4096
)

// Store persists the IM state document (channels without credential values and
// room reply bindings). Production uses object storage; tests use MemoryStore.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state *State) error
}

// OSSStore persists im/state.json with conditional (ETag) writes. A concurrent
// writer surfaces as oss.ErrPreconditionFailed -> 409 conflict instead of
// silently overwriting newer state.
type OSSStore struct {
	OSS oss.StorageClient
}

func (s *OSSStore) Load(ctx context.Context) (*State, error) {
	var lastErr error
	for attempt := 0; attempt < stateLoadRetries; attempt++ {
		meta, err := s.OSS.StatMeta(ctx, stateKey)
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
		state.etag = meta.ETag
		state.persisted = true
		return state, nil
	}
	return nil, Errorf(http.StatusServiceUnavailable, "IM 状态并发更新，请重试：%v", lastErr)
}

func (s *OSSStore) readBound(ctx context.Context, etag string) ([]byte, error) {
	if rr, ok := s.OSS.(oss.RangeReader); ok {
		rc, err := rr.OpenRange(ctx, stateKey, 0, -1, etag)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, maxStateDocSize))
	}
	raw, err := s.OSS.GetObject(ctx, stateKey)
	if err != nil {
		return nil, err
	}
	meta, err := s.OSS.StatMeta(ctx, stateKey)
	if err != nil {
		return nil, err
	}
	if meta.ETag != etag {
		return nil, oss.ErrPreconditionFailed
	}
	return raw, nil
}

func (s *OSSStore) Save(ctx context.Context, state *State) error {
	if state == nil {
		return Errorf(http.StatusInternalServerError, "IM 状态为空")
	}
	raw, err := MarshalState(state)
	if err != nil {
		return err
	}
	var perr error
	if state.persisted {
		if state.etag == "" {
			return Errorf(http.StatusInternalServerError, "IM 状态存储未提供版本标识，无法安全并发更新")
		}
		perr = s.OSS.PutObjectIfMatch(ctx, stateKey, raw, state.etag)
	} else {
		perr = s.OSS.PutObjectIfAbsent(ctx, stateKey, raw)
	}
	if perr != nil {
		switch {
		case errors.Is(perr, oss.ErrPreconditionFailed):
			return Errorf(http.StatusConflict, "IM 配置已被并发修改，请刷新后重试")
		case errors.Is(perr, oss.ErrConditionalUnsupported):
			return Errorf(http.StatusInternalServerError, "IM 状态存储不支持条件写入")
		}
		return perr
	}
	state.persisted = true
	if meta, err := s.OSS.StatMeta(ctx, stateKey); err == nil {
		state.etag = meta.ETag
	} else {
		sum := md5.Sum(raw)
		state.etag = hex.EncodeToString(sum[:])
	}
	return nil
}

// MemoryStore keeps state in memory; used by tests and object-storage-less
// controller runs.
type MemoryStore struct {
	mu   sync.Mutex
	data []byte
	etag string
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
		state.persisted = true
		state.etag = s.etag
	}
	state.ensure()
	return state, nil
}

func (s *MemoryStore) Save(_ context.Context, state *State) error {
	raw, err := MarshalState(state)
	if err != nil {
		return err
	}
	sum := md5.Sum(raw)
	etag := hex.EncodeToString(sum[:])
	s.mu.Lock()
	if state.persisted && state.etag != "" && state.etag != s.etag {
		s.mu.Unlock()
		return Errorf(http.StatusConflict, "IM 配置已被并发修改，请刷新后重试")
	}
	s.data = raw
	s.etag = etag
	s.mu.Unlock()
	state.persisted = true
	state.etag = etag
	return nil
}

// SecretStore keeps credential maps outside the state document. MemorySecretStore
// is for tests/no object storage; OSSSecretStore persists one object per
// channel under im/secrets/<id>.json.
type SecretStore interface {
	Put(ctx context.Context, ref string, value string) error
	Get(ctx context.Context, ref string) (string, error)
	Delete(ctx context.Context, ref string) error
}

type MemorySecretStore struct {
	mu   sync.Mutex
	data map[string]string
}

func NewMemorySecretStore() *MemorySecretStore {
	return &MemorySecretStore{data: map[string]string{}}
}

func (s *MemorySecretStore) Put(_ context.Context, ref, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[ref] = value
	return nil
}

func (s *MemorySecretStore) Get(_ context.Context, ref string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.data[ref]
	if !ok {
		return "", os.ErrNotExist
	}
	return value, nil
}

func (s *MemorySecretStore) Delete(_ context.Context, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, ref)
	return nil
}

type OSSSecretStore struct {
	OSS oss.StorageClient
}

// secretObjectKey mirrors enterprise secret key sanitization so a corrupt
// channel ID can never escape the im/secrets/ prefix.
func secretObjectKey(ref string) string {
	ref = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return -1
	}, ref)
	return secretPrefix + ref + ".json"
}

func (s *OSSSecretStore) Put(ctx context.Context, ref, value string) error {
	if s.OSS == nil {
		return errors.New("secret storage unavailable")
	}
	return s.OSS.PutObject(ctx, secretObjectKey(ref), []byte(value))
}

func (s *OSSSecretStore) Get(ctx context.Context, ref string) (string, error) {
	if s.OSS == nil {
		return "", errors.New("secret storage unavailable")
	}
	raw, err := s.OSS.GetObject(ctx, secretObjectKey(ref))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *OSSSecretStore) Delete(ctx context.Context, ref string) error {
	if s.OSS == nil {
		return nil
	}
	// The shared OSS interface has no delete primitive; overwrite with an
	// empty marker so stale credential material is not readable.
	return s.OSS.PutObject(ctx, secretObjectKey(ref), nil)
}

func channelSecretRef(channelID string) string { return "channel-" + channelID }
