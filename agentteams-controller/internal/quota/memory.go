package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryStore is an in-process Store used by unit tests and by embedded
// deployments without object storage. It applies the same conditional-write
// semantics as OSSStore: conflicting mutations fail with ErrConflict so the
// caller re-reads.
type MemoryStore struct {
	mu       sync.Mutex
	policies map[string]memEntry
	ledgers  map[string]memEntry
	events   map[string]UsageEvent
	objects  map[string][]byte
	// FailWrites makes every conditional write fail with ErrUnavailable, for
	// testing fail-closed behaviour.
	FailWrites bool
	clock      int64
}

type memEntry struct {
	data  []byte
	etag  string
	clock int64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		policies: map[string]memEntry{},
		ledgers:  map[string]memEntry{},
		events:   map[string]UsageEvent{},
		objects:  map[string][]byte{},
	}
}

func (m *MemoryStore) nextETagLocked() string {
	m.clock++
	return fmt.Sprintf("etag-%d", m.clock)
}

func (m *MemoryStore) GetPolicy(_ context.Context, subject Subject) (Policy, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.policies[subject.String()]
	if !ok {
		return Policy{}, "", false, nil
	}
	var p Policy
	if err := json.Unmarshal(e.data, &p); err != nil {
		return Policy{}, "", false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return p, e.etag, true, nil
}

func (m *MemoryStore) PutPolicy(_ context.Context, subject Subject, policy Policy, etag string, exists bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites {
		return ErrUnavailable
	}
	key := subject.String()
	cur, ok := m.policies[key]
	if exists {
		if !ok || cur.etag != etag {
			return ErrConflict
		}
	} else if ok {
		return ErrConflict
	}
	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	m.policies[key] = memEntry{data: data, etag: m.nextETagLocked()}
	return nil
}

func (m *MemoryStore) GetLedger(_ context.Context, subject Subject) (Ledger, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.ledgers[subject.String()]
	if !ok {
		return Ledger{Revision: 0, Buckets: map[string]*Bucket{}}, "", false, nil
	}
	var l Ledger
	if err := json.Unmarshal(e.data, &l); err != nil {
		return Ledger{}, "", false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if l.Buckets == nil {
		l.Buckets = map[string]*Bucket{}
	}
	return l, e.etag, true, nil
}

func (m *MemoryStore) PutLedger(_ context.Context, subject Subject, ledger Ledger, etag string, exists bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites {
		return ErrUnavailable
	}
	key := subject.String()
	cur, ok := m.ledgers[key]
	if exists {
		if !ok || cur.etag != etag {
			return ErrConflict
		}
	} else if ok {
		return ErrConflict
	}
	data, err := json.Marshal(ledger)
	if err != nil {
		return err
	}
	m.ledgers[key] = memEntry{data: data, etag: m.nextETagLocked()}
	return nil
}

func (m *MemoryStore) PutEvent(_ context.Context, ev UsageEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites {
		return false, ErrUnavailable
	}
	if _, ok := m.events[ev.ID]; ok {
		return false, nil
	}
	m.events[ev.ID] = ev
	return true, nil
}

func (m *MemoryStore) ListEvents(_ context.Context, from, to time.Time) ([]UsageEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []UsageEvent
	for _, ev := range m.events {
		if ev.TS.Before(from) || ev.TS.After(to) {
			continue
		}
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TS.Equal(out[j].TS) {
			return out[i].ID < out[j].ID
		}
		return out[i].TS.Before(out[j].TS)
	})
	return out, nil
}

func (m *MemoryStore) ListLedgers(context.Context) ([]Subject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Subject
	for key := range m.ledgers {
		kind, name, ok := strings.Cut(key, "/")
		if !ok {
			continue
		}
		s := Subject{Kind: kind, Name: name}
		if s.Valid() {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out, nil
}

func (m *MemoryStore) PutObject(_ context.Context, key string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrites {
		return ErrUnavailable
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	m.objects[key] = buf
	return nil
}

func (m *MemoryStore) GetObject(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	buf := make([]byte, len(data))
	copy(buf, data)
	return buf, nil
}

func (m *MemoryStore) DeleteObject(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *MemoryStore) ListObjects(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for key := range m.objects {
		if strings.HasPrefix(key, prefix) {
			out = append(out, strings.TrimPrefix(key, prefix))
		}
	}
	sort.Strings(out)
	return out, nil
}

var errNotFound = os.ErrNotExist

func isNotFound(err error) bool { return errors.Is(err, errNotFound) }
