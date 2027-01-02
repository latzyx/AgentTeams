package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestFoundationStateSizeAndPreservation(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	for name, store := range map[string]Store{"memory": NewMemoryStore(), "object": &OSSStore{OSS: raw}} {
		t.Run(name, func(t *testing.T) {
			state, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			state.SyncNotice = "x"
			body, _ := json.Marshal(state)
			state.SyncNotice = strings.Repeat("x", maxStateDocSize-len(body)+1)
			if err := store.Save(ctx, state); err != nil {
				t.Fatalf("exact boundary: %v", err)
			}
			state, err = store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := len(state.SyncNotice)
			state.SyncNotice += "!"
			if err := store.Save(ctx, state); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
				t.Fatalf("too large: %v", err)
			}
			read, err := store.Load(ctx)
			if err != nil || len(read.SyncNotice) != want {
				t.Fatalf("old document was not preserved: %v", err)
			}
		})
	}
	oversized := newState()
	oversized.SyncNotice = strings.Repeat("x", maxStateDocSize)
	payload, _ := json.Marshal(oversized)
	if err := raw.PutObject(ctx, stateKey, payload); err != nil {
		t.Fatal(err)
	}
	if _, err := (&OSSStore{OSS: raw}).Load(ctx); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized existing state: %v", err)
	}
}

func TestFoundationSessionSizeAndPreservation(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	for name, store := range map[string]SessionStore{"memory": NewMemorySessionStore(), "object": &OSSSessionStore{OSS: raw}} {
		t.Run(name, func(t *testing.T) {
			doc, etag, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			doc.Sessions = []*Session{{ID: "synthetic", Token: "x"}}
			body, _ := json.Marshal(doc)
			doc.Sessions[0].Token = strings.Repeat("x", maxStateDocSize-len(body)+1)
			if err := store.Save(ctx, doc, etag); err != nil {
				t.Fatalf("exact boundary: %v", err)
			}
			doc, etag, err = store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := len(doc.Sessions[0].Token)
			doc.Sessions[0].Token += "!"
			if err := store.Save(ctx, doc, etag); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
				t.Fatalf("too large: %v", err)
			}
			saved, _, err := store.Load(ctx)
			if err != nil || len(saved.Sessions[0].Token) != want {
				t.Fatalf("old sessions were not preserved: %v", err)
			}
		})
	}
	doc := newSessionDoc()
	doc.Sessions = []*Session{{ID: "synthetic", Token: strings.Repeat("x", maxStateDocSize)}}
	payload, _ := json.Marshal(doc)
	if err := raw.PutObject(ctx, sessionStateKey, payload); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&OSSSessionStore{OSS: raw}).Load(ctx); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized existing sessions: %v", err)
	}
}

type misleadingMetadata struct{ *ossfake.Memory }

func (m misleadingMetadata) StatMeta(ctx context.Context, key string) (oss.ObjectMeta, error) {
	meta, err := m.Memory.StatMeta(ctx, key)
	meta.Size = 0 // simulate a backend that cannot report size
	return meta, err
}

type withoutRange struct{ oss.StorageClient }

func TestFoundationChecksActualBytesWhenMetadataSizeUnavailable(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	m := misleadingMetadata{raw}
	// Construct a valid object padded with whitespace: silently truncating it
	// would have produced successful JSON decoding before this fix.
	small, _ := json.Marshal(newState())
	padded := append(small, []byte(strings.Repeat(" ", maxStateDocSize))...)
	if err := raw.PutObject(ctx, stateKey, padded); err != nil {
		t.Fatal(err)
	}
	small, _ = json.Marshal(newSessionDoc())
	padded = append(small, []byte(strings.Repeat(" ", maxStateDocSize))...)
	if err := raw.PutObject(ctx, sessionStateKey, padded); err != nil {
		t.Fatal(err)
	}
	for name, backend := range map[string]oss.StorageClient{"range": m, "whole": withoutRange{m}} {
		t.Run(name, func(t *testing.T) {
			if _, err := (&OSSStore{OSS: backend}).Load(ctx); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
				t.Fatalf("state size: %v", err)
			}
			if _, _, err := (&OSSSessionStore{OSS: backend}).Load(ctx); err == nil || errorStatus(t, err) != http.StatusRequestEntityTooLarge {
				t.Fatalf("session size: %v", err)
			}
		})
	}
}

func TestFoundationStrictCASFailsClosed(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	st := &OSSStore{OSS: raw}
	ss := &OSSSessionStore{OSS: raw}
	state, _ := st.Load(ctx)
	state.SyncNotice = "unchanged"
	if err := st.Save(ctx, state); err != nil {
		t.Fatal(err)
	}
	doc, etag, _ := ss.Load(ctx)
	doc.Sessions = []*Session{{ID: "unchanged"}}
	if err := ss.Save(ctx, doc, etag); err != nil {
		t.Fatal(err)
	}
	raw.StrictUnsupported.Store(true)
	state, _ = st.Load(ctx)
	state.SyncNotice = "changed"
	if err := st.Save(ctx, state); err == nil {
		t.Fatal("non-atomic state write accepted")
	}
	doc, etag, _ = ss.Load(ctx)
	doc.Sessions[0].ID = "changed"
	if err := ss.Save(ctx, doc, etag); !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("non-atomic session write: %v", err)
	}
	state, _ = st.Load(ctx)
	doc, _, _ = ss.Load(ctx)
	if state.SyncNotice != "unchanged" || doc.Sessions[0].ID != "unchanged" {
		t.Fatal("failed CAS overwrote existing values")
	}
}

type blockedHumanCreation struct {
	client.Client
	started, release chan struct{}
	once             sync.Once
}

func (b *blockedHumanCreation) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*v1beta1.Human); ok {
		b.once.Do(func() { close(b.started) })
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.Client.Create(ctx, obj, opts...)
}
func TestFoundationCrossReplicaDirectoryGuard(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	seed, k8s := testService(t)
	blocker := &blockedHumanCreation{Client: k8s, started: make(chan struct{}), release: make(chan struct{})}
	a := NewService(seed.cfg, &OSSStore{OSS: raw}, blocker, "default", "")
	b := NewService(seed.cfg, &OSSStore{OSS: raw}, k8s, "default", "")
	a.Secrets = b.Secrets
	source, err := b.CreateSyncSource(ctx, SyncSourceInput{ID: "other", Kind: SyncKindIM, Provider: "mock"})
	if err != nil {
		t.Fatal(err)
	}
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	plan, err := a.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := a.Sync(ctx, plan.Revision, &rules, false); done <- err }()
	var unblock sync.Once
	defer unblock.Do(func() { close(blocker.release) })
	select {
	case <-blocker.started:
	case err := <-done:
		t.Fatalf("first sync stopped before Human Create: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("first sync did not reach Human Create")
	}
	for name, try := range map[string]func() error{
		"legacy":  func() error { _, err := b.Sync(ctx, plan.Revision, &rules, false); return err },
		"generic": func() error { _, err := b.RunSyncSource(ctx, "other", SyncTriggerManual, "admin", false); return err },
		"source-update": func() error {
			_, err := b.UpdateSyncSource(ctx, "other", SyncSourceInput{Revision: source.Revision})
			return err
		},
		"source-delete": func() error { return b.DeleteSyncSource(ctx, "other", source.Revision) },
	} {
		if err := try(); err == nil || errorStatus(t, err) != http.StatusConflict {
			t.Fatalf("%s was not blocked: %v", name, err)
		}
	}
	if len(listHumans(t, k8s)) != 0 {
		t.Fatal("competing replica wrote identities")
	}
	unblock.Do(func() { close(blocker.release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, err := b.store.Load(ctx)
	if err != nil || state.SyncOperation != nil {
		t.Fatalf("guard not released: %v", err)
	}
	if len(listHumans(t, k8s)) == 0 {
		t.Fatal("winning sync did not apply identities")
	}
	if _, err := b.RunSyncSource(ctx, "other", SyncTriggerManual, "admin", false); err != nil {
		t.Fatalf("next sync after release: %v", err)
	}
}

func TestFoundationGuardRetainsOwnershipWithoutTimeoutTakeover(t *testing.T) {
	ctx := t.Context()
	store := NewMemoryStore()
	a := NewService(Config{}, store, nil, "default", "")
	b := NewService(Config{}, store, nil, "default", "")
	token, err := a.acquireSyncGuard(ctx, "organization")
	if err != nil {
		t.Fatal(err)
	}
	state, _ := store.Load(ctx)
	state.SyncOperation.StartedAt = "2000-01-01T00:00:00Z"
	if err := store.Save(ctx, state); err != nil {
		t.Fatal(err)
	}
	if _, err := b.acquireSyncGuard(ctx, "source-sync"); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("abandoned guard was stolen: %v", err)
	}
	if err := b.releaseSyncGuard(ctx, "wrong-owner"); err == nil {
		t.Fatal("wrong owner released guard")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	var failure error
	a.completeSyncGuard(canceled, token, &failure)
	if failure != nil {
		t.Fatal(failure)
	}
	if _, err := b.acquireSyncGuard(ctx, "source-sync"); err != nil {
		t.Fatal(err)
	}
}

func TestFoundationCrossReplicaEndpointRevocation(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	seed, _ := testService(t)
	a := NewService(seed.cfg, &OSSStore{OSS: raw}, nil, "default", "")
	b := NewService(seed.cfg, &OSSStore{OSS: raw}, nil, "default", "")
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	stage, err := a.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
	if err != nil {
		t.Fatal(err)
	}
	published, err := a.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "publish", Version: "v1", Revision: stage["revision"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	key, err := a.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "key-create", Revision: published["revision"].(string), Label: "test", ExpiresInDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	token := key["apiKey"].(string)
	caller, err := b.Authenticate(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, status, err := b.ChatCompletions(ctx, "ep", []byte(`{}`), caller); err != nil || status != 200 {
		t.Fatalf("before revoke: %v %d", err, status)
	}
	endpoints, err := a.ListEndpoints(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "key-revoke", Revision: key["revision"].(string), KeyID: endpoints[0].Keys[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Authenticate(ctx, token); err == nil {
		t.Fatal("warm replica authenticated revoked key")
	}
	if _, code, err := b.ChatCompletions(ctx, "ep", []byte(`{}`), caller); err == nil || code != http.StatusForbidden {
		t.Fatalf("stale caller retained authority: %v %d", err, code)
	}
}

func TestFoundationEndpointLimitUpdateKeepsInflight(t *testing.T) {
	s := NewService(Config{}, NewMemoryStore(), nil, "default", "")
	rel1, ok := s.acquireEndpointSlot("ep", 2)
	if !ok {
		t.Fatal("first denied")
	}
	rel2, ok := s.acquireEndpointSlot("ep", 2)
	if !ok {
		t.Fatal("second denied")
	}
	if _, ok := s.acquireEndpointSlot("ep", 1); ok {
		t.Fatal("lower cap forgot active requests")
	}
	rel1()
	if _, ok := s.acquireEndpointSlot("ep", 1); ok {
		t.Fatal("existing request exceeds new cap")
	}
	rel2()
	rel2()
	rel3, ok := s.acquireEndpointSlot("ep", 1)
	if !ok {
		t.Fatal("slot not released")
	}
	rel3()
	if s.activeRequests.Load() != 0 {
		t.Fatalf("inflight %d", s.activeRequests.Load())
	}
}

type uncertainHumanCreation struct{ client.Client }

func (u uncertainHumanCreation) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := u.Client.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if _, ok := obj.(*v1beta1.Human); ok {
		return context.DeadlineExceeded
	}
	return nil
}

func TestFoundationPartialIdentityWriteRetainsGuard(t *testing.T) {
	ctx := t.Context()
	raw := ossfake.NewMemory()
	seed, k8s := testService(t)
	a := NewService(seed.cfg, &OSSStore{OSS: raw}, uncertainHumanCreation{k8s}, "default", "")
	b := NewService(seed.cfg, &OSSStore{OSS: raw}, k8s, "default", "")
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	plan, err := a.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Sync(ctx, plan.Revision, &rules, false); err == nil || errorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("uncertain mutation must report recovery: %v", err)
	}
	if len(listHumans(t, k8s)) != 1 {
		t.Fatal("test did not reproduce mutation before timeout")
	}
	state, err := b.store.Load(ctx)
	if err != nil || state.SyncOperation == nil || !state.Incomplete {
		t.Fatalf("partial operation guard was lost: %v", err)
	}
	org, err := b.Organization(ctx)
	if err != nil || org.SyncOperationKind != "organization" || org.SyncOperationStartedAt == "" {
		t.Fatalf("admin recovery metadata missing: %#v %v", org, err)
	}
	if _, err := b.Sync(ctx, plan.Revision, &rules, false); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("uncertain predecessor was automatically taken over: %v", err)
	}
}

type interleavedStateWrite struct {
	*ossfake.Memory
	after []byte
}

func (o *interleavedStateWrite) PutObjectIfMatchStrict(ctx context.Context, key string, body []byte, etag string) error {
	if err := o.Memory.PutObjectIfMatchStrict(ctx, key, body, etag); err != nil {
		return err
	}
	if o.after != nil {
		return o.Memory.PutObject(ctx, key, o.after)
	}
	return nil
}
func TestFoundationNeverBindsStaleWriteToSuccessorETag(t *testing.T) {
	ctx := t.Context()
	raw := &interleavedStateWrite{Memory: ossfake.NewMemory()}
	store := &OSSStore{OSS: raw}
	svc := NewService(Config{}, store, nil, "default", "")
	initial, _ := store.Load(ctx)
	initial.SyncNotice = "initial"
	if err := svc.saveState(ctx, initial); err != nil {
		t.Fatal(err)
	}
	pending, _ := store.Load(ctx)
	pending.SyncNotice = "writer-a"
	successor := newState()
	successor.SyncNotice = "writer-b"
	raw.after, _ = json.Marshal(successor)
	if err := svc.saveState(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if pending.etag != "" {
		t.Fatal("stale writer-a state was bound to writer-b ETag")
	}
	cached, err := svc.cachedState(ctx)
	if err != nil || cached.SyncNotice != "writer-b" {
		t.Fatalf("stale authorization snapshot republished: %#v %v", cached, err)
	}
	pending.SyncNotice = "wrong"
	if err := store.Save(ctx, pending); err == nil {
		t.Fatal("stale body used successor's ETag")
	}
}

type revokeDuringChildSave struct {
	SessionStore
	revoke func()
	once   sync.Once
}

func (s *revokeDuringChildSave) Save(ctx context.Context, doc *SessionDoc, etag string) error {
	if len(doc.Sessions) > 1 {
		s.once.Do(s.revoke)
	}
	return s.SessionStore.Save(ctx, doc, etag)
}

func TestFoundationCannotMintFromRevokedParent(t *testing.T) {
	ctx := t.Context()
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	for name, store := range map[string]SessionStore{"memory": nil, "shared": NewMemorySessionStore()} {
		t.Run(name, func(t *testing.T) {
			s := NewService(Config{}, NewMemoryStore(), nil, "default", "")
			s.SessionStore = store
			parent, err := s.IssueAPITokenContext(ctx, caller, "")
			if err != nil {
				t.Fatal(err)
			}
			if !s.RevokeSession(parent.ID) {
				t.Fatal("parent revoke failed")
			}
			if _, err := s.IssueAPITokenContext(ctx, caller, parent.Token); err == nil || errorStatus(t, err) != http.StatusUnauthorized {
				t.Fatalf("revoked parent minted independent token: %v", err)
			}
		})
	}
	raw := ossfake.NewMemory()
	shared := &OSSSessionStore{OSS: raw}
	a := NewService(Config{}, NewMemoryStore(), nil, "default", "")
	b := NewService(Config{}, NewMemoryStore(), nil, "default", "")
	a.SessionStore, b.SessionStore = shared, shared
	parent, err := a.IssueAPITokenContext(ctx, caller, "")
	if err != nil {
		t.Fatal(err)
	}
	a.SessionStore = &revokeDuringChildSave{SessionStore: shared, revoke: func() {
		if !b.RevokeSession(parent.ID) {
			t.Fatal("concurrent revoke failed")
		}
	}}
	if _, err := a.IssueAPITokenContext(ctx, caller, parent.Token); err == nil || errorStatus(t, err) != http.StatusUnauthorized {
		t.Fatalf("CAS retry minted orphan child: %v", err)
	}
	doc, _, err := shared.Load(ctx)
	if err != nil || len(doc.Sessions) != 0 {
		t.Fatalf("revoked sessions remain: %#v %v", doc, err)
	}
}
