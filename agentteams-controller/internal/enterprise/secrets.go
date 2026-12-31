package enterprise

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const secretPrefix = "enterprise/secrets/"

// SecretStore keeps write-only material (endpoint Worker API invocation keys)
// out of the enterprise state document. MemorySecretStore is used for tests
// and local runs without object storage; OSSSecretStore persists one object
// per secret alongside the state document.
type SecretStore interface {
	Put(ctx context.Context, ref, value string) error
	Get(ctx context.Context, ref string) (string, error)
	Delete(ctx context.Context, ref string) error
}

// MemorySecretStore keeps secrets in process memory.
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

// OSSSecretStore stores each secret under enterprise/secrets/<ref>.
type OSSSecretStore struct {
	OSS oss.StorageClient
}

func secretKey(ref string) string {
	// Refs are generated hex ids; strip any unexpected path separators so a
	// corrupted state document cannot escape the secrets prefix.
	ref = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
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
	return s.OSS.PutObject(ctx, secretKey(ref), []byte(value))
}

func (s *OSSSecretStore) Get(ctx context.Context, ref string) (string, error) {
	if s.OSS == nil {
		return "", errors.New("secret storage unavailable")
	}
	raw, err := s.OSS.GetObject(ctx, secretKey(ref))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *OSSSecretStore) Delete(ctx context.Context, ref string) error {
	// The OSS client has no delete primitive in the shared interface; the
	// enterprise state document no longer references the secret, so an
	// overwrite with an empty marker avoids leaving usable key material.
	if s.OSS == nil {
		return nil
	}
	return s.OSS.PutObject(ctx, secretKey(ref), nil)
}
