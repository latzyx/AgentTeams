package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const stateKey = "enterprise/state.json"

// Store persists the enterprise state document. Production uses object
// storage (shared across controller replicas); tests use MemoryStore.
type Store interface {
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, state *State) error
}

// OSSStore keeps the single state document at enterprise/state.json.
type OSSStore struct {
	OSS oss.StorageClient
}

func (s *OSSStore) Load(ctx context.Context) (*State, error) {
	raw, err := s.OSS.GetObject(ctx, stateKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newState(), nil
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

func (s *OSSStore) Save(ctx context.Context, state *State) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.OSS.PutObject(ctx, stateKey, raw)
}

// MemoryStore keeps state in memory. Safe for tests and for a controller
// running without object storage.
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
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data = raw
	s.mu.Unlock()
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
	if s.Autoscale.MaxWorkers == 0 && s.Autoscale.MinWorkers == 0 && s.Autoscale.TargetConcurrency == 0 && s.Autoscale.ScaleIntervalSeconds == 0 {
		s.Autoscale = AutoscalePolicy{MinWorkers: 1, MaxWorkers: 4, TargetConcurrency: 4, ScaleIntervalSeconds: 60}
	}
}
