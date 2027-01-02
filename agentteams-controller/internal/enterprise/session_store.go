package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const sessionStateKey = "enterprise/sessions.json"

var errSessionConflict = errors.New("enterprise session state changed")

// SessionDoc is the persistent enterprise session/ticket/login-state document.
// It is stored separately from State so high-frequency auth writes do not
// contend with endpoint/state mutations. When Service.SessionStore is nil,
// sessions live in controller memory (single-replica/dev mode).
type SessionDoc struct {
	Sessions    []*Session              `json:"sessions"`
	Tickets     map[string]*loginTicket `json:"tickets,omitempty"`
	LoginStates map[string]time.Time    `json:"loginStates,omitempty"`
}

func newSessionDoc() *SessionDoc {
	return &SessionDoc{
		Sessions:    []*Session{},
		Tickets:     map[string]*loginTicket{},
		LoginStates: map[string]time.Time{},
	}
}

func (d *SessionDoc) ensure() {
	if d.Sessions == nil {
		d.Sessions = []*Session{}
	}
	if d.Tickets == nil {
		d.Tickets = map[string]*loginTicket{}
	}
	if d.LoginStates == nil {
		d.LoginStates = map[string]time.Time{}
	}
}

func (d *SessionDoc) cleanup(now time.Time) {
	d.ensure()
	kept := d.Sessions[:0]
	for _, sess := range d.Sessions {
		if sess != nil && now.Before(sess.Expires) {
			kept = append(kept, sess)
		}
	}
	d.Sessions = kept
	for ticket, entry := range d.Tickets {
		if entry == nil || !now.Before(entry.Expires) {
			delete(d.Tickets, ticket)
		}
	}
	for state, exp := range d.LoginStates {
		if !now.Before(exp) {
			delete(d.LoginStates, state)
		}
	}
}

func (d *SessionDoc) byToken(token string) *Session {
	for _, sess := range d.Sessions {
		if sess != nil && sess.Token == token {
			return sess
		}
	}
	return nil
}

func (d *SessionDoc) removeSessions(removed map[string]bool) {
	kept := d.Sessions[:0]
	for _, sess := range d.Sessions {
		if sess != nil && removed[sess.ID] {
			continue
		}
		kept = append(kept, sess)
	}
	d.Sessions = kept
}

func (d *SessionDoc) descendants(seed map[string]bool) map[string]bool {
	removed := map[string]bool{}
	for id := range seed {
		removed[id] = true
	}
	for changed := true; changed; {
		changed = false
		for _, sess := range d.Sessions {
			if sess == nil || removed[sess.ID] {
				continue
			}
			if sess.ParentID != "" && removed[sess.ParentID] {
				removed[sess.ID] = true
				changed = true
			}
		}
	}
	return removed
}

// SessionStore persists enterprise session/ticket/login-state documents with
// optimistic concurrency so multiple controller replicas share live sessions.
type SessionStore interface {
	Load(ctx context.Context) (*SessionDoc, string, error)
	Save(ctx context.Context, doc *SessionDoc, etag string) error
}

// OSSSessionStore persists SessionDoc at enterprise/sessions.json using ETag
// conditional writes (If-Match, or If-None-Match on first creation).
type OSSSessionStore struct {
	OSS oss.StorageClient
}

func (s *OSSSessionStore) Load(ctx context.Context) (*SessionDoc, string, error) {
	if s.OSS == nil {
		return nil, "", errors.New("session storage unavailable")
	}
	meta, err := s.OSS.StatMeta(ctx, sessionStateKey)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newSessionDoc(), "", nil
		}
		return nil, "", err
	}
	if err := checkDocumentSize(meta.Size); err != nil {
		return nil, "", err
	}
	if meta.ETag == "" {
		return nil, "", errors.New("session storage missing ETag")
	}
	var raw []byte
	if rr, ok := s.OSS.(oss.RangeReader); ok {
		rc, err := rr.OpenRange(ctx, sessionStateKey, 0, -1, meta.ETag)
		if err != nil {
			return nil, "", err
		}
		raw, err = readEnterpriseDocument(rc)
		rc.Close()
		if err != nil {
			return nil, "", err
		}
	} else {
		raw, err = s.OSS.GetObject(ctx, sessionStateKey)
		if err != nil {
			return nil, "", err
		}
		after, err := s.OSS.StatMeta(ctx, sessionStateKey)
		if err != nil {
			return nil, "", err
		}
		if after.ETag != meta.ETag {
			return nil, "", errSessionConflict
		}
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return nil, "", err
	}
	doc := newSessionDoc()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, doc); err != nil {
			return nil, "", err
		}
	}
	doc.ensure()
	return doc, meta.ETag, nil
}

func (s *OSSSessionStore) Save(ctx context.Context, doc *SessionDoc, etag string) error {
	if s.OSS == nil {
		return errors.New("session storage unavailable")
	}
	if doc == nil {
		return errors.New("nil session document")
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return err
	}
	err = writeEnterpriseDocument(ctx, s.OSS, sessionStateKey, raw, etag)
	if err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return errSessionConflict
		}
		return err
	}
	return nil
}

// MemorySessionStore is an in-process SessionStore for tests and deployments
// without object storage. Multiple Service instances sharing one store behave
// like replicas sharing storage.
type MemorySessionStore struct {
	mu      sync.Mutex
	data    []byte
	version int
}

func NewMemorySessionStore() *MemorySessionStore { return &MemorySessionStore{} }

func (s *MemorySessionStore) loadLocked() (string, *SessionDoc, error) {
	doc := newSessionDoc()
	if len(s.data) > 0 {
		if err := checkDocumentSize(int64(len(s.data))); err != nil {
			return "", nil, err
		}
		if err := json.Unmarshal(s.data, doc); err != nil {
			return "", nil, err
		}
	}
	doc.ensure()
	return "v" + strconv.Itoa(s.version), doc, nil
}

func (s *MemorySessionStore) Load(_ context.Context) (*SessionDoc, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	etag, doc, err := s.loadLocked()
	return doc, etag, err
}

func (s *MemorySessionStore) Save(_ context.Context, doc *SessionDoc, etag string) error {
	if doc == nil {
		return errors.New("nil session document")
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err := checkDocumentSize(int64(len(raw))); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, _, err := s.loadLocked()
	if err != nil {
		return err
	}
	if etag != current {
		return errSessionConflict
	}
	s.data = raw
	s.version++
	return nil
}

// mutateSessionDoc loads, mutates and conditionally saves the shared session
// document, retrying optimistic-concurrency conflicts.
func (s *Service) mutateSessionDoc(ctx context.Context, fn func(doc *SessionDoc) (bool, error)) error {
	for attempt := 0; attempt < 5; attempt++ {
		doc, etag, err := s.SessionStore.Load(ctx)
		if err != nil {
			if errors.Is(err, errSessionConflict) || errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			return err
		}
		doc.ensure()
		changed, err := fn(doc)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		err = s.SessionStore.Save(ctx, doc, etag)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errSessionConflict) {
			return err
		}
	}
	return errorf(503, "企业会话状态并发更新，请重试")
}

func (s *Service) loadSessionDoc(ctx context.Context) (*SessionDoc, error) {
	doc, _, err := s.SessionStore.Load(ctx)
	if err != nil {
		return nil, err
	}
	doc.ensure()
	return doc, nil
}
