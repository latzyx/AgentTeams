package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestOSSStoreOptimisticConcurrency(t *testing.T) {
	ctx := context.Background()
	raw := ossfake.NewMemory()
	replicaA := &OSSStore{OSS: raw}
	replicaB := &OSSStore{OSS: raw}

	// Two replicas load the missing document; only one create succeeds.
	stateA, err := replicaA.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateB, err := replicaB.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateA.SyncNotice = "from-a"
	if err := replicaA.Save(ctx, stateA); err != nil {
		t.Fatalf("first create: %v", err)
	}
	stateB.SyncNotice = "from-b"
	err = replicaB.Save(ctx, stateB)
	if errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("stale create should conflict, got %v", err)
	}
	// The conflict maps to HTTP 409 at the handler boundary.
	rec := httptest.NewRecorder()
	writeErr(rec, err)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "并发") {
		t.Fatalf("conflict response: %d %s", rec.Code, rec.Body.String())
	}

	// Both load the same version; the first write wins, the second is 409.
	stateA, err = replicaA.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateB, err = replicaB.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateA.SyncNotice = "a-v2"
	if err := replicaA.Save(ctx, stateA); err != nil {
		t.Fatalf("first update: %v", err)
	}
	stateB.SyncNotice = "b-lost"
	err = replicaB.Save(ctx, stateB)
	if errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("stale update should conflict, got %v", err)
	}
	// Reloading picks up the winning write and allows the next update.
	stateB, err = replicaB.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stateB.SyncNotice != "a-v2" {
		t.Fatalf("expected winner state, got %q", stateB.SyncNotice)
	}
	stateB.SyncNotice = "b-v3"
	if err := replicaB.Save(ctx, stateB); err != nil {
		t.Fatalf("fresh update: %v", err)
	}
	final, err := replicaA.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if final.SyncNotice != "b-v3" {
		t.Fatalf("final state = %q", final.SyncNotice)
	}
}

func TestOSSStoreConcurrentUpdatesNoLostWrites(t *testing.T) {
	ctx := context.Background()
	raw := ossfake.NewMemory()
	replica := &OSSStore{OSS: raw}

	const workers = 6
	const increments = 5
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < increments; n++ {
				for attempt := 0; attempt < 100; attempt++ {
					state, err := replica.Load(ctx)
					if err != nil {
						errCh <- err
						return
					}
					state.VPCCounter++
					err = replica.Save(ctx, state)
					if err == nil {
						break
					}
					var e *Error
					if errors.As(err, &e) && e.Status == http.StatusConflict {
						continue
					}
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent update: %v", err)
	}
	final, err := replica.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if final.VPCCounter != workers*increments {
		t.Fatalf("counter = %d, want %d (lost writes)", final.VPCCounter, workers*increments)
	}
}

func TestAutoscaleScalerKubernetesWorkers(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t,
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: "default"}},
	)
	status, err := svc.GetAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Workers != 2 {
		t.Fatalf("workers = %d, want 2", status.Workers)
	}

	// Scaler adapter is pluggable and errors propagate.
	boom := errors.New("scaler down")
	svc.Scaler = staticScaler{workers: 7}
	status, err = svc.GetAutoscale(ctx)
	if err != nil || status.Workers != 7 {
		t.Fatalf("custom scaler: %+v %v", status, err)
	}
	svc.Scaler = staticScaler{err: boom}
	if _, err := svc.EvaluateAutoscale(ctx); !errors.Is(err, boom) {
		t.Fatalf("expected scaler error, got %v", err)
	}
}

type staticScaler struct {
	workers int
	err     error
}

func (s staticScaler) Workers(context.Context, AutoscalePolicy, AutoscaleMetrics) (int, error) {
	return s.workers, s.err
}

func TestAutoscaleLocalScalerDeterministic(t *testing.T) {
	ctx := context.Background()
	svc := NewService(Config{Enabled: true}, NewMemoryStore(), nil, "default", "")

	svc.activeRequests.Store(3)
	status, err := svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 0, MaxWorkers: 4, TargetConcurrency: 2, ScaleIntervalSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	if status.ActiveRequests != 3 || status.DesiredWorkers != 2 || status.Workers != 2 {
		t.Fatalf("unexpected status: %+v", status)
	}

	svc.activeRequests.Store(0)
	status, err = svc.GetAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredWorkers != 0 || status.Workers != 0 {
		t.Fatalf("idle status: %+v", status)
	}

	status, err = svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: false, MinWorkers: 1, MaxWorkers: 4, TargetConcurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredWorkers != 1 || status.Workers != 1 {
		t.Fatalf("disabled policy status: %+v", status)
	}

	// Very large targetConcurrency must not overflow the ceiling division.
	svc.activeRequests.Store(5)
	status, err = svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 0, MaxWorkers: 4, TargetConcurrency: math.MaxInt})
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredWorkers != 1 || status.Workers != 1 {
		t.Fatalf("overflow-safe status: %+v", status)
	}
}

func TestSessionRevocationTransitive(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	identity := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	root, err := svc.IssueAPIToken(identity, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := svc.IssueAPIToken(identity, root.Token)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := svc.IssueAPIToken(identity, child.Token)
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentID != root.ID || grandchild.ParentID != child.ID {
		t.Fatalf("unexpected parent chain: %q -> %q -> %q", root.ID, child.ParentID, grandchild.ParentID)
	}
	for _, tok := range []string{root.Token, child.Token, grandchild.Token} {
		if _, err := svc.Authenticate(ctx, tok); err != nil {
			t.Fatalf("token should be valid before revoke: %v", err)
		}
	}
	if !svc.RevokeSession(root.ID) {
		t.Fatal("revoke root returned false")
	}
	for _, tok := range []string{root.Token, child.Token, grandchild.Token} {
		if _, err := svc.Authenticate(ctx, tok); err == nil {
			t.Fatalf("token survived root revocation")
		}
	}

	// Revoking a middle session keeps the root but drops the middle and below.
	root2, _ := svc.IssueAPIToken(identity, "")
	child2, _ := svc.IssueAPIToken(identity, root2.Token)
	grandchild2, _ := svc.IssueAPIToken(identity, child2.Token)
	if !svc.RevokeSession(child2.ID) {
		t.Fatal("revoke middle returned false")
	}
	if _, err := svc.Authenticate(ctx, root2.Token); err != nil {
		t.Fatalf("root should survive child revocation: %v", err)
	}
	for _, tok := range []string{child2.Token, grandchild2.Token} {
		if _, err := svc.Authenticate(ctx, tok); err == nil {
			t.Fatalf("descendant survived child revocation")
		}
	}

	// Logout uses the same transitive rule.
	root3, _ := svc.IssueAPIToken(identity, "")
	child3, _ := svc.IssueAPIToken(identity, root3.Token)
	grandchild3, _ := svc.IssueAPIToken(identity, child3.Token)
	if !svc.Logout(root3.Token) {
		t.Fatal("logout returned false")
	}
	for _, tok := range []string{root3.Token, child3.Token, grandchild3.Token} {
		if _, err := svc.Authenticate(ctx, tok); err == nil {
			t.Fatalf("token survived logout")
		}
	}
}

func TestMatrixProxyRejectsOffboardedSession(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
	h := NewHandler(svc)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	ticket, err := svc.CompleteLogin(ctx, "mock:wecom-admin")
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := svc.ExchangeTicket(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	token := payload["token"].(string)

	callProxy := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		h.MatrixProxy(rec, req)
		return rec
	}
	if rec := callProxy(); rec.Code != http.StatusOK {
		t.Fatalf("valid session proxy: %d %s", rec.Code, rec.Body.String())
	}

	// Removing the Human CR (offboarding outside sync) revokes proxy access
	// immediately even though the in-memory session still exists.
	var human v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: "wecom-wecom-admin", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, &human); err != nil {
		t.Fatal(err)
	}
	if rec := callProxy(); rec.Code != http.StatusUnauthorized {
		t.Fatalf("offboarded session reached matrix proxy: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDecodeJSONRejectsTrailingData(t *testing.T) {
	svc, _ := testService(t)
	h := NewHandler(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/enterprise/autoscale",
		strings.NewReader(`{"enabled":true,"minWorkers":1,"maxWorkers":2,"targetConcurrency":2}{"extra":1}`)).
		WithContext(adminCtx())
	h.PutAutoscale(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON accepted: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v1/enterprise/autoscale",
		strings.NewReader(`{"enabled":true,"minWorkers":1,"maxWorkers":2,"targetConcurrency":2,"scaleIntervalSeconds":30}`)).
		WithContext(adminCtx())
	h.PutAutoscale(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid policy rejected: %d %s", rec.Code, rec.Body.String())
	}
	var status AutoscaleStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || !status.Policy.Enabled {
		t.Fatalf("unexpected autoscale response: %s (%v)", rec.Body.String(), err)
	}
}
