package enterprise

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const (
	stateKey         = "enterprise/state.json"
	maxStateDocSize  = 8 << 20
	stateLoadRetries = 5
)

// Store persists the enterprise state document. Production uses object
// storage (shared across controller replicas); tests use MemoryStore.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state *State) error
}

// Versioned stores can validate an authorization cache without downloading the document.
// The empty version denotes a missing document, never an existing unversioned object.
type versionedStore interface {
	Version(context.Context) (string, error)
}

// All enterprise writes must fail closed if the backend cannot perform atomic
// conditional writes. The regular MinIO If-Match method can degrade to check-then-put.
type strictDocumentWriter interface {
	PutObjectIfMatchStrict(context.Context, string, []byte, string) error
	PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
}

func writeEnterpriseDocument(ctx context.Context, sc oss.StorageClient, key string, raw []byte, etag string) error {
	strict, ok := sc.(strictDocumentWriter)
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	if etag == "" {
		return strict.PutObjectIfNoneMatchStrict(ctx, key, raw)
	}
	return strict.PutObjectIfMatchStrict(ctx, key, raw, etag)
}

func checkDocumentSize(size int64) error {
	if size > maxStateDocSize {
		return errorf(http.StatusRequestEntityTooLarge, "企业存储文档超过 8 MiB 上限，未写入变更")
	}
	return nil
}

func readEnterpriseDocument(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxStateDocSize+1))
	if err != nil {
		return nil, err
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return nil, err
	}
	return raw, nil
}

// OSSStore keeps the single state document at enterprise/state.json.
//
// Load records the object's ETag on the returned State and Save writes it
// with a conditional request bound to that ETag (If-Match, or If-None-Match
// for the first write). A concurrent writer therefore surfaces as
// oss.ErrPreconditionFailed, which is returned as a 409 conflict instead of
// silently overwriting the newer state.
type OSSStore struct {
	OSS oss.StorageClient
}

func (s *OSSStore) Version(ctx context.Context) (string, error) {
	meta, err := s.OSS.StatMeta(ctx, stateKey)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if meta.ETag == "" {
		return "", errorf(http.StatusServiceUnavailable, "企业状态存储未提供版本标识")
	}
	if err := checkDocumentSize(meta.Size); err != nil {
		return "", err
	}
	return meta.ETag, nil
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
		if err := checkDocumentSize(meta.Size); err != nil {
			return nil, err
		}
		if meta.ETag == "" {
			return nil, errorf(http.StatusServiceUnavailable, "企业状态存储未提供版本标识")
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
	return nil, errorf(http.StatusServiceUnavailable, "企业状态并发更新，请重试：%v", lastErr)
}

// readBound reads the state document only if its ETag is still etag, so a
// write between StatMeta and the read cannot produce a stale body paired
// with the newer version.
func (s *OSSStore) readBound(ctx context.Context, etag string) ([]byte, error) {
	if rr, ok := s.OSS.(oss.RangeReader); ok {
		rc, err := rr.OpenRange(ctx, stateKey, 0, -1, etag)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return readEnterpriseDocument(rc)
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
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return nil, err
	}
	return raw, nil
}

func (s *OSSStore) Save(ctx context.Context, state *State) error {
	if state == nil {
		return errorf(http.StatusInternalServerError, "企业状态为空")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return err
	}
	if state.persisted {
		if state.etag == "" {
			return errorf(http.StatusInternalServerError, "企业状态存储未提供版本标识，无法安全并发更新")
		}
	}
	perr := writeEnterpriseDocument(ctx, s.OSS, stateKey, raw, state.etag)
	if perr != nil {
		switch {
		case errors.Is(perr, oss.ErrPreconditionFailed):
			return errorf(http.StatusConflict, "企业状态已被并发修改，请刷新后重试")
		case errors.Is(perr, oss.ErrConditionalUnsupported):
			return errorf(http.StatusInternalServerError, "企业状态存储不支持条件写入")
		}
		return perr
	}
	state.persisted = true
	// Never bind our old body to another replica's post-write ETag. For
	// single-part MD5 stores this is cheap; otherwise verify the bound body.
	state.etag = ""
	if meta, err := s.OSS.StatMeta(ctx, stateKey); err == nil && meta.ETag != "" {
		sum := md5.Sum(raw)
		if meta.ETag == hex.EncodeToString(sum[:]) {
			state.etag = meta.ETag
		} else if written, err := s.readBound(ctx, meta.ETag); err == nil && bytes.Equal(raw, written) {
			state.etag = meta.ETag
		}
	}
	return nil
}

// MemoryStore keeps state in memory. Safe for tests and for a controller
// running without object storage.
type MemoryStore struct {
	mu      sync.Mutex
	data    []byte
	version uint64
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{} }

func (s *MemoryStore) versionLocked() string {
	if len(s.data) == 0 {
		return ""
	}
	return strconv.FormatUint(s.version, 10)
}

func (s *MemoryStore) Version(_ context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.versionLocked(), nil
}

func (s *MemoryStore) Load(_ context.Context) (*State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := newState()
	if len(s.data) > 0 {
		if err := checkDocumentSize(int64(len(s.data))); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(s.data, state); err != nil {
			return nil, err
		}
		state.persisted = true
		state.etag = s.versionLocked()
	}
	state.ensure()
	return state, nil
}

func (s *MemoryStore) Save(_ context.Context, state *State) error {
	if state == nil {
		return errorf(http.StatusInternalServerError, "企业状态为空")
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.etag != s.versionLocked() {
		return errorf(http.StatusConflict, "企业状态已被并发修改，请刷新后重试")
	}
	s.data = raw
	s.version++
	state.persisted = true
	state.etag = s.versionLocked()
	return nil
}

func newState() *State {
	return &State{
		Departments: []Department{},
		Members:     []Member{},
		Rules:       []Rule{},
		Endpoints:   map[string]*Endpoint{},
		Autoscale: AutoscalePolicy{
			Enabled:              false,
			MinWorkers:           1,
			MaxWorkers:           4,
			TargetConcurrency:    4,
			ScaleIntervalSeconds: 60,
		},
	}
}

// ensure normalizes nil slices/maps so JSON responses always carry arrays and
// objects (the dashboard expects `[]` and `{}`).
func (s *State) ensure() {
	if s.Departments == nil {
		s.Departments = []Department{}
	}
	if s.Members == nil {
		s.Members = []Member{}
	}
	if s.Rules == nil {
		s.Rules = []Rule{}
	}
	if s.Endpoints == nil {
		s.Endpoints = map[string]*Endpoint{}
	}
	if s.Policies == nil {
		s.Policies = []ToolPolicy{}
	}
	if s.VPCs == nil {
		s.VPCs = []VPC{}
	}
	if s.RemoteAgents == nil {
		s.RemoteAgents = []RemoteAgent{}
	}
	if s.Images == nil {
		s.Images = []CustomImage{}
	}
	if s.AgentShares == nil {
		s.AgentShares = []AgentShare{}
	}
	if s.Autoscale.MaxWorkers == 0 && s.Autoscale.MinWorkers == 0 && s.Autoscale.TargetConcurrency == 0 && s.Autoscale.ScaleIntervalSeconds == 0 {
		s.Autoscale = AutoscalePolicy{MinWorkers: 1, MaxWorkers: 4, TargetConcurrency: 4, ScaleIntervalSeconds: 60}
	}
}
