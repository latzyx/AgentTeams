package quota

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// Store is the persistence boundary for quota policies, ledgers, usage events
// and lease references. The object-store implementation uses conditional
// writes so multiple controller replicas share a consistent view; the memory
// implementation is for unit tests and OSS-less embedded setups.
type Store interface {
	GetPolicy(ctx context.Context, subject Subject) (Policy, string, bool, error)
	PutPolicy(ctx context.Context, subject Subject, policy Policy, etag string, exists bool) error

	GetLedger(ctx context.Context, subject Subject) (Ledger, string, bool, error)
	PutLedger(ctx context.Context, subject Subject, ledger Ledger, etag string, exists bool) error

	// PutEvent stores ev idempotently by ev.ID. created is false when an event
	// with the same id already exists.
	PutEvent(ctx context.Context, ev UsageEvent) (created bool, err error)
	ListEvents(ctx context.Context, from, to time.Time) ([]UsageEvent, error)

	// ListLedgers lists subjects that currently have a ledger object.
	ListLedgers(ctx context.Context) ([]Subject, error)

	PutObject(ctx context.Context, key string, data []byte) error
	GetObject(ctx context.Context, key string) ([]byte, error)
	DeleteObject(ctx context.Context, key string) error
	ListObjects(ctx context.Context, prefix string) ([]string, error)
}

func policyKey(subject Subject) string {
	return policyPrefix + subject.Kind + "/" + subject.Name + ".json"
}

func ledgerKey(subject Subject) string {
	return ledgerPrefix + subject.Kind + "/" + subject.Name + ".json"
}

func eventKey(ev UsageEvent) string {
	id := ev.ID
	if !safeKeyPart(id) {
		sum := sha256.Sum256([]byte(id))
		id = hex.EncodeToString(sum[:16])
	}
	return eventPrefix + ev.TS.UTC().Format("2006-01-02") + "/" + id + ".json"
}

func leaseRefKey(ref string) string {
	sum := sha256.Sum256([]byte(ref))
	return leaseRefPrefix + hex.EncodeToString(sum[:16]) + ".json"
}

func safeKeyPart(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return s != "." && s != ".."
}

// OSSStore persists quota state in the controller's object storage. Every
// mutation is a conditional write (If-Match / If-None-Match); a backend that
// cannot provide conditional writes fails closed with ErrUnavailable.
type OSSStore struct {
	OSS oss.StorageClient
}

func NewOSSStore(sc oss.StorageClient) *OSSStore { return &OSSStore{OSS: sc} }

func mapOSSErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, oss.ErrPreconditionFailed):
		return ErrConflict
	case errors.Is(err, oss.ErrConditionalUnsupported), errors.Is(err, oss.ErrStorageUnavailable), errors.Is(err, oss.ErrStorageBucketUnavailable):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	case errors.Is(err, os.ErrNotExist):
		return err
	default:
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
}

// readWithETag stat-before-get so a concurrent writer between the calls makes
// the subsequent conditional put fail (412) instead of overwriting newer
// state with a stale mutation.
func (s *OSSStore) readWithETag(ctx context.Context, key string) ([]byte, string, bool, error) {
	if s.OSS == nil {
		return nil, "", false, ErrUnavailable
	}
	meta, err := s.OSS.StatMeta(ctx, key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", false, nil
		}
		return nil, "", false, mapOSSErr(err)
	}
	data, err := s.OSS.GetObject(ctx, key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", false, nil
		}
		return nil, "", false, mapOSSErr(err)
	}
	return data, meta.ETag, true, nil
}

func (s *OSSStore) putConditional(ctx context.Context, key string, data []byte, etag string, exists bool) error {
	if s.OSS == nil {
		return ErrUnavailable
	}
	if exists {
		if etag == "" {
			return fmt.Errorf("%w: missing etag for conditional write", ErrUnavailable)
		}
		err := s.OSS.PutObjectIfMatch(ctx, key, data, etag)
		return mapOSSErr(err)
	}
	err := s.OSS.PutObjectIfAbsent(ctx, key, data)
	return mapOSSErr(err)
}

func (s *OSSStore) GetPolicy(ctx context.Context, subject Subject) (Policy, string, bool, error) {
	data, etag, exists, err := s.readWithETag(ctx, policyKey(subject))
	if err != nil || !exists {
		return Policy{}, "", false, err
	}
	var p Policy
	if err := json.Unmarshal(data, &p); err != nil {
		return Policy{}, "", false, fmt.Errorf("%w: decode policy: %v", ErrUnavailable, err)
	}
	return p, etag, true, nil
}

func (s *OSSStore) PutPolicy(ctx context.Context, subject Subject, policy Policy, etag string, exists bool) error {
	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.putConditional(ctx, policyKey(subject), data, etag, exists)
}

func (s *OSSStore) GetLedger(ctx context.Context, subject Subject) (Ledger, string, bool, error) {
	data, etag, exists, err := s.readWithETag(ctx, ledgerKey(subject))
	if err != nil || !exists {
		return Ledger{Revision: 0, Buckets: map[string]*Bucket{}}, "", false, err
	}
	var l Ledger
	if err := json.Unmarshal(data, &l); err != nil {
		return Ledger{}, "", false, fmt.Errorf("%w: decode ledger: %v", ErrUnavailable, err)
	}
	if l.Buckets == nil {
		l.Buckets = map[string]*Bucket{}
	}
	return l, etag, true, nil
}

func (s *OSSStore) PutLedger(ctx context.Context, subject Subject, ledger Ledger, etag string, exists bool) error {
	data, err := json.Marshal(ledger)
	if err != nil {
		return err
	}
	return s.putConditional(ctx, ledgerKey(subject), data, etag, exists)
}

func (s *OSSStore) PutEvent(ctx context.Context, ev UsageEvent) (bool, error) {
	if s.OSS == nil {
		return false, ErrUnavailable
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return false, err
	}
	err = s.OSS.PutObjectIfAbsent(ctx, eventKey(ev), data)
	if errors.Is(err, oss.ErrPreconditionFailed) {
		return false, nil
	}
	if err != nil {
		return false, mapOSSErr(err)
	}
	return true, nil
}

func (s *OSSStore) ListEvents(ctx context.Context, from, to time.Time) ([]UsageEvent, error) {
	if s.OSS == nil {
		return nil, ErrUnavailable
	}
	if from.After(to) {
		return nil, nil
	}
	var events []UsageEvent
	for day := from.UTC().Truncate(24 * time.Hour); !day.After(to.UTC()); day = day.AddDate(0, 0, 1) {
		prefix := eventPrefix + day.Format("2006-01-02") + "/"
		keys, err := s.OSS.ListObjects(ctx, prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, mapOSSErr(err)
		}
		sort.Strings(keys)
		for _, name := range keys {
			full := name
			if !strings.HasPrefix(full, prefix) {
				full = prefix + strings.TrimPrefix(name, "/")
			}
			data, err := s.OSS.GetObject(ctx, full)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, mapOSSErr(err)
			}
			var ev UsageEvent
			if err := json.Unmarshal(data, &ev); err != nil {
				return nil, fmt.Errorf("%w: decode usage event %s: %v", ErrUnavailable, full, err)
			}
			events = append(events, ev)
		}
	}
	return events, nil
}

func (s *OSSStore) ListLedgers(ctx context.Context) ([]Subject, error) {
	if s.OSS == nil {
		return nil, ErrUnavailable
	}
	keys, err := s.OSS.ListObjects(ctx, ledgerPrefix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, mapOSSErr(err)
	}
	var subjects []Subject
	for _, key := range keys {
		full := key
		if !strings.HasPrefix(full, ledgerPrefix) {
			full = ledgerPrefix + strings.TrimPrefix(key, "/")
		}
		rel := strings.TrimPrefix(full, ledgerPrefix)
		rel = strings.TrimSuffix(rel, ".json")
		kind, name, ok := strings.Cut(rel, "/")
		if !ok || name == "" || strings.Contains(name, "/") {
			continue
		}
		s := Subject{Kind: kind, Name: name}
		if s.Valid() {
			subjects = append(subjects, s)
		}
	}
	return subjects, nil
}

func (s *OSSStore) PutObject(ctx context.Context, key string, data []byte) error {
	if s.OSS == nil {
		return ErrUnavailable
	}
	return mapOSSErr(s.OSS.PutObject(ctx, key, data))
}

func (s *OSSStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	if s.OSS == nil {
		return nil, ErrUnavailable
	}
	data, err := s.OSS.GetObject(ctx, key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, mapOSSErr(err)
	}
	return data, nil
}

func (s *OSSStore) DeleteObject(ctx context.Context, key string) error {
	if s.OSS == nil {
		return ErrUnavailable
	}
	if err := s.OSS.DeleteObject(ctx, key); err != nil && !errors.Is(err, os.ErrNotExist) {
		return mapOSSErr(err)
	}
	return nil
}

func (s *OSSStore) ListObjects(ctx context.Context, prefix string) ([]string, error) {
	if s.OSS == nil {
		return nil, ErrUnavailable
	}
	keys, err := s.OSS.ListObjects(ctx, prefix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, mapOSSErr(err)
	}
	return keys, nil
}
