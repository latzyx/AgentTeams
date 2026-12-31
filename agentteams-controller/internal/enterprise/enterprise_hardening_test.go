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
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
	derived, err := svc.IssueAPIToken(&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "wecom-wecom-admin", HumanPermissionLevel: 1}, token)
	if err != nil {
		t.Fatal(err)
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
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil)
	req.Header.Set("Authorization", "Bearer "+derived.Token)
	h.MatrixProxy(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("derived token reached matrix proxy after Human CR removal: %d %s", rec.Code, rec.Body.String())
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

func TestStaticAdminAPITokenDoesNotRequireHumanCR(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	caller := &authpkg.CallerIdentity{
		Role:                 authpkg.RoleAdmin,
		Username:             "admin",
		MatrixUserID:         "@admin:test.local",
		HumanPermissionLevel: 1,
	}
	sess, err := svc.IssueAPIToken(caller, "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.HumanBound {
		t.Fatal("static administrator token must not be marked Human-bound without a Human CR")
	}
	identity, err := svc.Authenticate(ctx, sess.Token)
	if err != nil {
		t.Fatalf("derived static admin token rejected: %v", err)
	}
	if identity.Role != authpkg.RoleAdmin || identity.HumanPermissionLevel != 1 {
		t.Fatalf("unexpected admin identity: %+v", identity)
	}
	// Chained derivations keep working and remain non-Human-bound.
	derived, err := svc.IssueAPIToken(caller, sess.Token)
	if err != nil {
		t.Fatal(err)
	}
	if derived.HumanBound {
		t.Fatal("chained token must inherit non-Human-bound")
	}
	if _, err := svc.Authenticate(ctx, derived.Token); err != nil {
		t.Fatalf("chained static admin token rejected: %v", err)
	}
	// The Matrix proxy accepts a valid static admin token as well.
	h := NewHandler(svc)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil)
	req.Header.Set("Authorization", "Bearer "+sess.Token)
	h.MatrixProxy(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("static admin matrix proxy: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminHumanCRBindingStillEnforced(t *testing.T) {
	ctx := context.Background()
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "matrix-admin", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{PermissionLevel: 1},
	}
	svc, k8s := testService(t, human)
	caller := &authpkg.CallerIdentity{
		Role:                 authpkg.RoleAdmin,
		Username:             "matrix-admin",
		MatrixUserID:         "@matrix-admin:test.local",
		HumanPermissionLevel: 1,
	}
	sess, err := svc.IssueAPIToken(caller, "")
	if err != nil {
		t.Fatal(err)
	}
	if !sess.HumanBound {
		t.Fatal("Matrix L1 administrator with a Human CR must stay Human-bound")
	}
	if _, err := svc.Authenticate(ctx, sess.Token); err != nil {
		t.Fatalf("valid L1 admin token rejected: %v", err)
	}
	var stored v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: "matrix-admin", Namespace: "default"}, &stored); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, sess.Token); err == nil {
		t.Fatal("L1 admin token survived Human CR removal")
	}
	if _, err := svc.MatrixSession(ctx, sess.Token); err == nil {
		t.Fatal("L1 admin matrix session survived Human CR removal")
	}
}

func TestEndpointPublishHealthProbeDoesNotHoldStateLock(t *testing.T) {
	ctx := context.Background()
	resetEndpointSemaphoresForTest()
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			startedOnce.Do(func() { close(started) })
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	cfg := Config{
		Enabled: true,
		Targets: map[string]TargetConfig{
			"hang-remote": {Kind: "remote", URL: upstream.URL},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	staged, err := svc.MutateEndpoint(ctx, "hang-ep", EndpointRequest{Action: "stage", Version: "v1", Target: "hang-remote"})
	if err != nil {
		t.Fatal(err)
	}
	publishDone := make(chan error, 1)
	go func() {
		_, err := svc.MutateEndpoint(ctx, "hang-ep", EndpointRequest{Action: "publish", Version: "v1", Revision: staged["revision"].(string)})
		publishDone <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("health probe did not start")
	}
	// While the probe hangs, an unrelated state mutation must not wait on it.
	stateDone := make(chan error, 1)
	go func() {
		_, err := svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 1, MaxWorkers: 2, TargetConcurrency: 2, ScaleIntervalSeconds: 30})
		stateDone <- err
	}()
	select {
	case err := <-stateDone:
		if err != nil {
			t.Fatalf("concurrent state mutation failed: %v", err)
		}
	case <-time.After(1 * time.Second):
		unblock()
		t.Fatal("state mutation blocked by endpoint health probe")
	}
	unblock()
	select {
	case err := <-publishDone:
		if err != nil {
			t.Fatalf("publish failed after healthy probe: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("publish did not finish after probe release")
	}
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ep := state.Endpoints["hang-ep"]; ep == nil || ep.Active != "v1" || !ep.Enabled {
		t.Fatalf("publish did not activate version: %+v", ep)
	}
}
