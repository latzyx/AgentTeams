package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestOrganizationSyncWritesIdentitySource(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	var human v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: humanNameFor("lin"), Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.IdentitySource == nil {
		t.Fatal("synced human must carry spec.identitySource")
	}
	if human.Spec.IdentitySource.Issuer != "wecom" || human.Spec.IdentitySource.Subject != "lin" {
		t.Fatalf("unexpected identitySource: %+v", human.Spec.IdentitySource)
	}
	if human.Status.InitialPassword != "" {
		t.Fatalf("external SSO human must not carry an initial password: %q", human.Status.InitialPassword)
	}
}

func TestOffboardingDeactivatesMatrixIdentityAndRevokesSession(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	ticket, err := svc.CompleteLogin(ctx, "mock:lin")
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := svc.ExchangeTicket(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	sessionToken := payload["token"].(string)
	if _, err := svc.Authenticate(ctx, sessionToken); err != nil {
		t.Fatal(err)
	}

	var deactivated []string
	svc.DeactivateHuman = func(_ context.Context, name string) error {
		deactivated = append(deactivated, name)
		return nil
	}
	svc.dir = &mutableDirectory{
		departments: []Department{{ID: 1, ParentID: 0, Name: "总部"}},
		users: []Identity{
			{UserID: "wecom-admin", Name: "系统管理员", MainDepartment: 1, Active: true},
		},
	}
	plan, err = svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, true); err != nil {
		t.Fatal(err)
	}
	wantHuman := humanNameFor("lin")
	if len(deactivated) != 2 { // lin and chen both removed
		t.Fatalf("deactivated=%v, want lin and chen", deactivated)
	}
	found := false
	for _, name := range deactivated {
		found = found || name == wantHuman
	}
	if !found {
		t.Fatalf("offboarded human %q was not deactivated: %v", wantHuman, deactivated)
	}
	// Existing enterprise session token must stop authenticating.
	if _, err := svc.Authenticate(ctx, sessionToken); err == nil {
		t.Fatal("offboarded session token still authenticates")
	}
}

func TestWorkerPathsReturn503WithoutK8sClient(t *testing.T) {
	ctx := context.Background()
	svc := NewService(Config{Enabled: true, MockMode: true}, NewMemoryStore(), nil, "default", "")
	if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Worker: "w1", WorkerKey: "k"}); errorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("stage worker without k8s client: %v", err)
	}

	// Pre-existing worker version publish must also be guarded.
	store := NewMemoryStore()
	state := newState()
	state.Endpoints["ep"] = &Endpoint{
		Name:     "ep",
		Revision: "rev-1",
		Versions: []EndpointVersion{{Version: "v1", Worker: "w1", WorkerKeyRef: "ref"}},
	}
	if err := store.Save(ctx, state); err != nil {
		t.Fatal(err)
	}
	svc2 := NewService(Config{Enabled: true, MockMode: true}, store, nil, "default", "")
	_, err := svc2.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "publish", Revision: "rev-1", Version: "v1"})
	if errorStatus(t, err) != http.StatusServiceUnavailable {
		t.Fatalf("publish worker without k8s client: %v", err)
	}
}

func TestHumanNameForDisambiguatesSanitizedIDs(t *testing.T) {
	a := humanNameFor("a_b")
	b := humanNameFor("a-b")
	c := humanNameFor("A_B")
	if a == b || a == c {
		t.Fatalf("names collide: %q %q %q", a, b, c)
	}
	if a != humanNameFor("a_b") {
		t.Fatal("humanNameFor must be stable for the same userId")
	}
	long := humanNameFor(strings.Repeat("x", 200))
	if len(long) > 63 {
		t.Fatalf("name length %d exceeds 63: %q", len(long), long)
	}
	if !strings.HasPrefix(a, "wecom-a-b-") {
		t.Fatalf("unexpected name format: %q", a)
	}
}

type countingStore struct {
	inner Store
	loads atomic.Int64
	delay time.Duration
}

func (s *countingStore) Load(ctx context.Context) (*State, error) {
	s.loads.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.inner.Load(ctx)
}

// Version validation is metadata-only: the regression still checks that warm
// requests do not download the full state on each call.
func (s *countingStore) Version(ctx context.Context) (string, error) {
	return s.inner.(versionedStore).Version(ctx)
}

func (s *countingStore) Save(ctx context.Context, state *State) error {
	return s.inner.Save(ctx, state)
}

func TestChatCompletionsUsesStateCacheNotStorePerRequest(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()
	store := &countingStore{inner: NewMemoryStore(), delay: 20 * time.Millisecond}
	cfg := Config{
		Enabled:  true,
		MockMode: true,
		Targets: map[string]TargetConfig{
			"remote": {Kind: "remote", URL: upstream.URL},
		},
	}
	svc := NewService(cfg, store, nil, "default", "")
	staged, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Target: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	published, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	maxConcurrent := 64
	if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "access", Revision: published["revision"].(string), MaxConcurrent: &maxConcurrent}); err != nil {
		t.Fatal(err)
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	store.loads.Store(0)
	const n = 24
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, code, err := svc.ChatCompletions(ctx, "ep", []byte(`{"messages":[]}`), admin); err != nil || code != http.StatusOK {
				if err != nil {
					errCh <- err
				} else {
					errCh <- errors.New("chat status " + http.StatusText(code))
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("concurrent chat requests were serialized: %v", elapsed)
	}
	if got := store.loads.Load(); got != 0 {
		t.Fatalf("chat completions hit the store %d times, want 0 (cached snapshot)", got)
	}
}

type blockingDirectory struct {
	*MockDirectory
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingDirectory) Users(ctx context.Context) ([]Identity, error) {
	d.once.Do(func() { close(d.started) })
	<-d.release
	return d.MockDirectory.Users(ctx)
}

func TestPreviewDoesNotHoldStateLockDuringDirectoryIO(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	dir := &blockingDirectory{MockDirectory: NewMockDirectory(), started: make(chan struct{}), release: make(chan struct{})}
	svc.dir = dir
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	done := make(chan error, 1)
	go func() {
		_, err := svc.Preview(ctx, &rules)
		done <- err
	}()
	select {
	case <-dir.started:
	case <-time.After(2 * time.Second):
		t.Fatal("preview did not reach directory read")
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 1, MaxWorkers: 2, TargetConcurrency: 2, ScaleIntervalSeconds: 30})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(1 * time.Second):
		close(dir.release)
		t.Fatal("state mutation blocked by directory preview I/O")
	}
	close(dir.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type recordingInvoker struct {
	worker string
	keyRef string
	body   []byte
}

func (r *recordingInvoker) Invoke(_ context.Context, worker, keyRef string, body []byte) ([]byte, int, error) {
	r.worker = worker
	r.keyRef = keyRef
	r.body = append([]byte(nil), body...)
	return []byte(`{"choices":[]}`), http.StatusOK, nil
}

func TestEndpointWorkerInvokerAdapterKeepsKeyOutOfState(t *testing.T) {
	ctx := context.Background()
	var gotAuth string
	workerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"worker-ok"},"finish_reason":"stop"}]}`))
	}))
	defer workerAPI.Close()
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default", Annotations: map[string]string{v1beta1.WorkerAPIDomain: "w1.example"}}},
	).Build()
	cfg := Config{Enabled: true, MockMode: true}
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	svc.WorkerEndpoint = func(context.Context, string) (string, error) { return workerAPI.URL, nil }
	staged, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Worker: "w1", WorkerKey: "super-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawState, _ := json.Marshal(state)
	if strings.Contains(string(rawState), "super-secret") {
		t.Fatalf("worker key persisted in state document: %s", rawState)
	}
	if strings.Contains(string(rawState), `"workerKey"`) {
		t.Fatalf("plain workerKey field persisted: %s", rawState)
	}
	view, err := svc.ListEndpoints(ctx, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	viewRaw, _ := json.Marshal(view)
	if strings.Contains(string(viewRaw), "super-secret") || strings.Contains(string(viewRaw), "workerKeyRef") {
		t.Fatalf("endpoint view leaked worker key material/ref: %s", viewRaw)
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	answer, code, err := svc.ChatCompletions(ctx, "ep", []byte(`{"messages":[]}`), admin)
	if err != nil || code != http.StatusOK || !strings.Contains(string(answer), "worker-ok") {
		t.Fatalf("worker invocation failed: %d %v %s", code, err, answer)
	}
	if gotAuth != "Bearer super-secret" {
		t.Fatalf("worker authorization header = %q", gotAuth)
	}

	// Replaceable adapter: a custom WorkerInvoker is used instead of HTTP.
	rec := &recordingInvoker{}
	svc.WorkerInvoker = rec
	if _, code, err := svc.ChatCompletions(ctx, "ep", []byte(`{"messages":[{"role":"user","content":"hi"}]}`), admin); err != nil || code != http.StatusOK {
		t.Fatalf("custom invoker call failed: %d %v", code, err)
	}
	if rec.worker != "w1" || rec.keyRef == "" || len(rec.body) == 0 {
		t.Fatalf("custom invoker not used correctly: %+v", rec)
	}
}

func TestMockModeGatesMockResponses(t *testing.T) {
	ctx := context.Background()
	makeSvc := func(mock bool) *Service {
		return NewService(Config{
			Enabled:  true,
			MockMode: mock,
			Targets:  map[string]TargetConfig{"mock-image": {Kind: "managed"}},
		}, NewMemoryStore(), nil, "default", "")
	}
	for _, mock := range []bool{false, true} {
		svc := makeSvc(mock)
		staged, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"}); err != nil {
			t.Fatal(err)
		}
		admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
		body, code, err := svc.ChatCompletions(ctx, "ep", []byte(`{"messages":[{"role":"user","content":"hi"}]}`), admin)
		if mock {
			if err != nil || code != http.StatusOK || !strings.Contains(string(body), "[mock]") {
				t.Fatalf("mock mode should answer mock 200: %d %v %s", code, err, body)
			}
		} else if code != http.StatusBadGateway {
			t.Fatalf("non-mock mode must reject target without URL: %d %v %s", code, err, body)
		}
	}
}

func TestFeatureFlagsGateExperimentalHandlers(t *testing.T) {
	svc := NewService(Config{Enabled: true}, NewMemoryStore(), nil, "default", "")
	h := NewHandler(svc)
	admin := adminCtx()
	for name, fn := range map[string]func(http.ResponseWriter, *http.Request){
		"mcp":       h.MCPPolicies,
		"cloud":     h.Cloud,
		"autoscale": h.Autoscale,
	} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/"+name, nil).WithContext(admin))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s handler enabled by default: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestMockAuthorizeDefaultsToNonAdmin(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	h := NewHandler(svc)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	target, err := svc.StartLogin("http://controller/callback")
	if err != nil {
		t.Fatal(err)
	}
	state := strings.TrimPrefix(target, "/api/v1/enterprise/wecom/mock/authorize?state=")
	rec := httptest.NewRecorder()
	h.WeComMockAuthorize(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/wecom/mock/authorize?state="+state, nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("mock authorize: %d %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "mock%3Alin") {
		t.Fatalf("default mock user should be non-admin lin, got %q", loc)
	}
}

func TestMatrixProxyRequiresMatrixTokenOutsideMockMode(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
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
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		h.MatrixProxy(rec, req)
		return rec
	}
	if rec := call(); rec.Code != http.StatusOK {
		t.Fatalf("mock mode should answer offline state: %d %s", rec.Code, rec.Body.String())
	}
	svc.cfg.MockMode = false
	if rec := call(); rec.Code != http.StatusBadGateway {
		t.Fatalf("non-mock mode without Matrix token must fail: %d %s", rec.Code, rec.Body.String())
	}
	// Forwarded path whitelist.
	bad := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_synapse/admin/v1/users", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	h.MatrixProxy(bad, req)
	if bad.Code != http.StatusNotFound {
		t.Fatalf("non-whitelisted matrix path forwarded: %d %s", bad.Code, bad.Body.String())
	}
}

type fakeCloudProvider struct {
	created bool
	deleted bool
}

func (f *fakeCloudProvider) Info() (string, string, string) { return "fake-cloud", "cn-test", "hosted" }
func (f *fakeCloudProvider) CreateVPC(_ context.Context, name, cidr, region string) (*VPC, error) {
	f.created = true
	return &VPC{ID: "vpc-fake", Name: name, CIDR: cidr, Region: region, Provider: "fake-cloud", Status: "available"}, nil
}
func (f *fakeCloudProvider) DeleteVPC(context.Context, string) error {
	f.deleted = true
	return nil
}
func (f *fakeCloudProvider) Connectivity(_ context.Context, vpc VPC) (map[string]any, error) {
	return map[string]any{"id": vpc.ID, "status": "available", "latencyMs": 12}, nil
}

func TestCloudProviderAdapterIsReplaceable(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	provider := &fakeCloudProvider{}
	svc.Cloud = provider
	info, err := svc.CloudInfo(ctx)
	if err != nil || info.Provider != "fake-cloud" || info.Region != "cn-test" {
		t.Fatalf("cloud info: %+v %v", info, err)
	}
	vpc, err := svc.CreateVPC(ctx, VPCRequest{Name: "prod", CIDR: "10.0.0.0/16"})
	if err != nil || vpc.ID != "vpc-fake" || vpc.Provider != "fake-cloud" || !provider.created {
		t.Fatalf("create vpc via provider: %+v %v", vpc, err)
	}
	conn, err := svc.VPCConnectivity(ctx, vpc.ID)
	if err != nil || conn["status"] != "available" || conn["latencyMs"] != 12 {
		t.Fatalf("connectivity via provider: %+v %v", conn, err)
	}
	if err := svc.DeleteVPC(ctx, vpc.ID); err != nil || !provider.deleted {
		t.Fatalf("delete via provider: %v", err)
	}
}

func TestWeComDirectoryOAuthBaseRootDepartmentAndTokenRefresh(t *testing.T) {
	var tokenRequests atomic.Int64
	var gotDept string
	var blockOnce sync.Once
	block := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			tokenRequests.Add(1)
			blockOnce.Do(func() { <-block })
			_, _ = w.Write([]byte(`{"errcode":0,"access_token":"tok","expires_in":7200}`))
		case "/cgi-bin/user/list":
			gotDept = r.URL.Query().Get("department_id")
			_, _ = w.Write([]byte(`{"errcode":0,"userlist":[{"userid":"u1","name":"U1","department":[42],"status":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	cfg := Config{
		Enabled:        true,
		MockMode:       true,
		WeComEnabled:   true,
		WeComCorpID:    "corp",
		WeComSecret:    "sec",
		WeComAPIBase:   api.URL,
		WeComOAuthBase: "https://oauth.example.test/",
		WeComRootDept:  42,
	}
	d := NewWeComDirectory(cfg)
	authURL := d.AuthorizeURL("state1", "http://cb")
	if !strings.HasPrefix(authURL, "https://oauth.example.test/connect/oauth2/authorize?") {
		t.Fatalf("authorize url did not use configured base: %q", authURL)
	}
	// Two concurrent token reads share one refresh HTTP request.
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.token(context.Background()); err != nil {
				errCh <- err
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(block)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := tokenRequests.Load(); got != 1 {
		t.Fatalf("token refresh issued %d HTTP requests, want 1", got)
	}
	users, err := d.Users(context.Background())
	if err != nil || len(users) != 1 || users[0].UserID != "u1" {
		t.Fatalf("users: %+v %v", users, err)
	}
	if gotDept != "42" {
		t.Fatalf("root department_id = %q, want 42", gotDept)
	}
}

func TestLoadConfigDefaultsOffAndMockProtection(t *testing.T) {
	for _, key := range []string{
		"AGENTTEAMS_ENTERPRISE_ENABLED", "AGENTTEAMS_ENTERPRISE_MOCK", "AGENTTEAMS_WECOM_MOCK",
		"AGENTTEAMS_WECOM_CORP_ID", "AGENTTEAMS_WECOM_AGENT_ID", "AGENTTEAMS_WECOM_SECRET",
		"AGENTTEAMS_ENTERPRISE_MCP_ENABLED", "AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED", "AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED",
	} {
		t.Setenv(key, "")
	}
	cfg := LoadConfig()
	if cfg.Enabled || cfg.MockMode || cfg.MCPEnabled || cfg.CloudEnabled || cfg.AutoscaleEnabled || cfg.WeComMock || cfg.WeComEnabled {
		t.Fatalf("enterprise config must default off: %+v", cfg)
	}
	t.Setenv("AGENTTEAMS_WECOM_MOCK", "1")
	if cfg := LoadConfig(); cfg.WeComMock || cfg.WeComEnabled {
		t.Fatalf("WECOM_MOCK without ENTERPRISE_MOCK must not enable mock: %+v", cfg)
	}
	t.Setenv("AGENTTEAMS_ENTERPRISE_MOCK", "1")
	if cfg := LoadConfig(); !cfg.MockMode || !cfg.WeComMock || !cfg.WeComEnabled {
		t.Fatalf("explicit mock mode should enable mock directory: %+v", cfg)
	}
	// Mock mode and real credentials are mutually exclusive.
	t.Setenv("AGENTTEAMS_WECOM_CORP_ID", "corp")
	t.Setenv("AGENTTEAMS_WECOM_AGENT_ID", "agent")
	t.Setenv("AGENTTEAMS_WECOM_SECRET", "secret")
	if cfg := LoadConfig(); cfg.MockMode || cfg.WeComMock || !cfg.WeComEnabled {
		t.Fatalf("mock mode must be ignored when real credentials exist: %+v", cfg)
	}
	t.Setenv("AGENTTEAMS_WECOM_CORP_ID", "")
	t.Setenv("AGENTTEAMS_WECOM_AGENT_ID", "")
	t.Setenv("AGENTTEAMS_WECOM_SECRET", "")
	t.Setenv("AGENTTEAMS_ENTERPRISE_ENABLED", "1")
	t.Setenv("AGENTTEAMS_ENTERPRISE_MCP_ENABLED", "1")
	t.Setenv("AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED", "1")
	t.Setenv("AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED", "1")
	if cfg := LoadConfig(); !cfg.Enabled || !cfg.MCPEnabled || !cfg.CloudEnabled || !cfg.AutoscaleEnabled {
		t.Fatalf("flags not loaded: %+v", cfg)
	}
}

func TestResourcesSeparatesDeployTargetsAndMCPServers(t *testing.T) {
	ctx := context.Background()
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	store := ossfake.NewMemory()
	doc, _ := json.Marshal(map[string]any{"name": "docs", "url": "http://mcp.invalid"})
	if err := store.PutObject(ctx, "mcp-servers/docs.json", doc); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Enabled:       true,
		MockMode:      true,
		WeComEnabled:  true,
		WeComMock:     true,
		MCPEnabled:    true,
		CloudEnabled:  true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
		Targets: map[string]TargetConfig{
			"docs": {Kind: "remote", URL: "http://remote.invalid"},
		},
	}
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	svc.OSS = store
	res, err := svc.Resources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Targets["docs"] != "remote" || res.DeployTargets["docs"] != "remote" {
		t.Fatalf("deployment target overwritten by MCP name: %+v", res)
	}
	if len(res.MCPServers) != 1 || res.MCPServers[0] != "docs" {
		t.Fatalf("mcp servers not separated: %+v", res.MCPServers)
	}
}

func TestKeyCreateRequiresRevision(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer upstream.Close()
	svc.cfg.Targets["remote"] = TargetConfig{Kind: "remote", URL: upstream.URL}
	staged, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "stage", Version: "v1", Target: "remote"})
	if err != nil {
		t.Fatal(err)
	}
	rev := staged["revision"].(string)
	if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "key-create", Label: "app", ExpiresInDays: 7}); errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("key-create without revision should conflict, got %v", err)
	}
	if _, err := svc.MutateEndpoint(ctx, "ep", EndpointRequest{Action: "key-create", Revision: rev, Label: "app", ExpiresInDays: 7}); err != nil {
		t.Fatal(err)
	}
}

func TestLogoutRejectsNonEnterpriseToken(t *testing.T) {
	svc := &Service{sessions: map[string]*Session{}, byID: map[string]*Session{}}
	if svc.Logout("matrix-token") {
		t.Fatal("logout accepted a non-ates_ token")
	}
	if _, err := svc.Authenticate(context.Background(), "atep_legacy"); !errors.Is(err, authpkg.ErrNotApplicable) {
		t.Fatalf("atep_ prefix must be rejected as not applicable, got %v", err)
	}
}

type concurrencyTrackingDirectory struct {
	*MockDirectory
	active atomic.Int32
	max    atomic.Int32
	delay  time.Duration
}

func (d *concurrencyTrackingDirectory) Users(ctx context.Context) ([]Identity, error) {
	n := d.active.Add(1)
	for {
		m := d.max.Load()
		if n <= m || d.max.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(d.delay)
	d.active.Add(-1)
	return d.MockDirectory.Users(ctx)
}

func TestConcurrentSyncIsSerialized(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	dir := &concurrencyTrackingDirectory{MockDirectory: NewMockDirectory(), delay: 50 * time.Millisecond}
	svc.dir = dir
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.Sync(ctx, plan.Revision, &rules, false)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		if errorStatus(t, err) != http.StatusConflict {
			t.Fatalf("concurrent sync failed unexpectedly: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("concurrent syncs succeeded=%d, want exactly 1 (second must see the updated revision)", succeeded)
	}
	if got := dir.max.Load(); got != 1 {
		t.Fatalf("directory reads overlapped across concurrent syncs: max=%d, want 1", got)
	}
}
