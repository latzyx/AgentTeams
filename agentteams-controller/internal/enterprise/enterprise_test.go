package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func testService(t *testing.T, objects ...client.Object) (*Service, client.Client) {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
	cfg := Config{
		Enabled:          true,
		MockMode:         true,
		WeComEnabled:     true,
		WeComMock:        true,
		MCPEnabled:       true,
		CloudEnabled:     true,
		AutoscaleEnabled: true,
		MatrixDomain:     "test.local",
		DashboardBase:    "/dashboard",
		Targets: map[string]TargetConfig{
			"remote-a":   {Kind: "remote", URL: "http://127.0.0.1:1/never", Token: "remote-secret"},
			"mock-image": {Kind: "managed", Image: "registry.example/agent@sha256:abc123"},
		},
	}
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	return svc, k8s
}

func adminCtx() context.Context {
	return context.WithValue(context.Background(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
}

func errorStatus(t *testing.T, err error) int {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("expected *Error, got %T: %v", err, err)
	}
	return e.Status
}

func TestOrganizationSyncAndLoginSessions(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)

	// Initial preview: every directory user is a create.
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Total != 3 || len(plan.Changes) != 3 || plan.NeedsConfirmation {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if plan.Changes[0].Action != "create" {
		t.Fatalf("expected create change, got %+v", plan.Changes[0])
	}
	for _, change := range plan.Changes {
		if change.After.Human == "" || change.After.UserID == "" {
			t.Fatalf("missing member identity: %+v", change.After)
		}
	}

	// A stale revision is rejected.
	if _, err := svc.Sync(ctx, "stale", &rules, false); errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("expected conflict for stale revision, got %v", err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	var human v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: "wecom-wecom-admin-4d98f6", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.PermissionLevel != 1 || human.Spec.DisplayName != "系统管理员" {
		t.Fatalf("unexpected admin human: %+v", human.Spec)
	}
	if err := k8s.Get(ctx, client.ObjectKey{Name: "wecom-lin-2f48b8", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if human.Spec.PermissionLevel != 2 || len(human.Spec.AccessibleTeams) != 1 || human.Spec.AccessibleTeams[0] != "ops" {
		t.Fatalf("unexpected lin human: %+v", human.Spec)
	}

	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Members) != 3 || org.SyncedAt == "" || org.Incomplete {
		t.Fatalf("unexpected organization: %+v", org)
	}

	// CompleteLogin only accepts synced active members; exchange issues a
	// one-use ticket and a session token accepted by the authenticator.
	ticket, err := svc.CompleteLogin(ctx, "mock:wecom-admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, again := svc.tickets[ticket]; !again {
		t.Fatal("ticket was not stored")
	}
	payload, session, err := svc.ExchangeTicket(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if payload["name"] != "wecom-wecom-admin-4d98f6" || payload["permissionLevel"] != 1 {
		t.Fatalf("unexpected exchange payload: %+v", payload)
	}
	if _, _, err := svc.ExchangeTicket(ctx, ticket); err == nil {
		t.Fatal("ticket must be single use")
	}
	if !strings.HasPrefix(session.Token, "ates_") || len(session.Token) != 48 {
		t.Fatalf("unexpected token format: %q", session.Token)
	}
	identity, err := svc.Authenticate(ctx, session.Token)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Role != authpkg.RoleAdmin || identity.Username != "wecom-wecom-admin-4d98f6" || identity.HumanPermissionLevel != 1 {
		t.Fatalf("unexpected identity: %+v", identity)
	}

	// API token issuance and revocation of the parent browser session.
	apiSession, err := svc.IssueAPIToken(identity, session.Token)
	if err != nil {
		t.Fatal(err)
	}
	if apiSession.Kind != "api" || apiSession.ParentID != session.ID {
		t.Fatalf("unexpected api session: %+v", apiSession)
	}
	if got := svc.ListSessions(); len(got) != 2 {
		t.Fatalf("expected 2 sessions, got %+v", got)
	}
	if !svc.RevokeSession(session.ID) {
		t.Fatal("revoke failed")
	}
	if _, err := svc.Authenticate(ctx, session.Token); err == nil {
		t.Fatal("revoked browser token still authenticates")
	}
	if _, err := svc.Authenticate(ctx, apiSession.Token); err == nil {
		t.Fatal("derived API token must be revoked with its parent")
	}
	if svc.ListSessions() != nil && len(svc.ListSessions()) != 0 {
		t.Fatalf("expected no sessions, got %+v", svc.ListSessions())
	}
}

type mutableDirectory struct {
	departments []Department
	users       []Identity
}

func (m *mutableDirectory) AuthorizeURL(string, string) string { return "" }
func (m *mutableDirectory) ResolveCode(context.Context, string) (*Identity, error) {
	return &m.users[0], nil
}
func (m *mutableDirectory) Departments(context.Context) ([]Department, error) {
	return m.departments, nil
}
func (m *mutableDirectory) Users(context.Context) ([]Identity, error) { return m.users, nil }

func TestOrganizationOffboardingRequiresConfirmation(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}

	dir := &mutableDirectory{
		departments: []Department{{ID: 1, ParentID: 0, Name: "总部"}},
		users: []Identity{
			{UserID: "wecom-admin", Name: "系统管理员", MainDepartment: 1, Active: true},
			{UserID: "lin", Name: "林晓", MainDepartment: 1, Position: "架构师", Active: true},
		},
	}
	svc.dir = dir
	plan, err = svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.NeedsConfirmation {
		t.Fatalf("expected offboarding confirmation: %+v", plan)
	}
	var actions []string
	for _, c := range plan.Changes {
		actions = append(actions, c.Action)
	}
	if !containsString(actions, "missing") || !containsString(actions, "update") {
		t.Fatalf("unexpected actions: %v", actions)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected confirmation error, got %v", err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, true); err != nil {
		t.Fatal(err)
	}
	// The removed member's Human CR is deleted and the member is suspended.
	var human v1beta1.Human
	err = k8s.Get(ctx, client.ObjectKey{Name: "wecom-chen-3abd72", Namespace: "default"}, &human)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected deleted human for removed member, got %v", err)
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range org.Members {
		if m.UserID == "chen" && m.Active {
			t.Fatalf("removed member still active: %+v", m)
		}
	}
}

func containsString(values []string, target string) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

func TestEndpointLifecycleAndInvocation(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer remote-secret" {
			t.Errorf("missing upstream bearer: %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"upstream-ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()
	cfg := Config{
		Enabled:      true,
		MockMode:     true,
		WeComEnabled: true,
		WeComMock:    true,
		MatrixDomain: "test.local",
		Targets: map[string]TargetConfig{
			"remote-a": {Kind: "remote", URL: upstream.URL, Token: "remote-secret"},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default", Annotations: map[string]string{v1beta1.WorkerAPIDomain: "w1.example"}}},
	).Build()
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}, {DepartmentID: 2, Teams: []string{"ops"}}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}

	// Stage a candidate on a new endpoint.
	if _, err := svc.MutateEndpoint(ctx, "Support", EndpointRequest{Action: "stage"}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("invalid name should be 400, got %v", err)
	}
	res, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Version: "v1.0.0", Target: "remote-a", Note: "first"})
	if err != nil {
		t.Fatal(err)
	}
	rev := res["revision"].(string)
	if rev == "" {
		t.Fatal("missing revision")
	}
	// Stale revision is rejected.
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Revision: "stale", Version: "v1.0.0"}); errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
	// Unknown target.
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Revision: rev, Version: "v2", Target: "mcp-missing"}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected invalid target, got %v", err)
	}
	// Cannot invoke before publish.
	adminCaller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	if _, code, err := svc.ChatCompletions(ctx, "support", []byte(`{"messages":[]}`), adminCaller); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before publish, got %d %v", code, err)
	}
	res, err = svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Revision: rev, Version: "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	rev = res["revision"].(string)

	// Access settings: only department 2.
	depts := []int{2}
	max := 2
	res, err = svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "access", Revision: rev, MaxConcurrent: &max, Departments: &depts})
	if err != nil {
		t.Fatal(err)
	}
	rev = res["revision"].(string)

	// Key creation returns the raw key once.
	created, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "key-create", Revision: rev, Label: "integration", ExpiresInDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	rawKey := created["apiKey"].(string)
	if !strings.HasPrefix(rawKey, "atk_") {
		t.Fatalf("unexpected key: %q", rawKey)
	}
	rev = created["revision"].(string)
	keyCaller, err := svc.Authenticate(ctx, rawKey)
	if err != nil || keyCaller.Role != RoleEndpointKey {
		t.Fatalf("key authentication failed: %+v %v", keyCaller, err)
	}

	// The endpoint key invokes the remote target through the proxy.
	answer, code, err := svc.ChatCompletions(ctx, "support", []byte(`{"model":"support","messages":[{"role":"user","content":"hi"}]}`), keyCaller)
	if err != nil || code != http.StatusOK {
		t.Fatalf("chat completion failed: %d %v", code, err)
	}
	if !strings.Contains(string(answer), "upstream-ok") {
		t.Fatalf("unexpected answer: %s", answer)
	}

	// Department scope: department 2 member allowed, department 1 denied.
	linCaller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "wecom-lin-2f48b8", HumanPermissionLevel: 2}
	if _, code, err := svc.ChatCompletions(ctx, "support", []byte(`{"messages":[]}`), linCaller); code != http.StatusOK {
		t.Fatalf("department member should be allowed: %d %v", code, err)
	}
	adminMember := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "wecom-wecom-admin-4d98f6", HumanPermissionLevel: 1}
	if _, code, err := svc.ChatCompletions(ctx, "support", []byte(`{"messages":[]}`), adminMember); code != http.StatusOK {
		t.Fatalf("level 1 member is admin: %d %v", code, err)
	}
	outsider := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "unknown", HumanPermissionLevel: 3}
	if _, code, _ := svc.ChatCompletions(ctx, "support", []byte(`{"messages":[]}`), outsider); code != http.StatusForbidden {
		t.Fatalf("unknown caller should be forbidden, got %d", code)
	}

	// Non-admin endpoint listing only shows enabled + granted endpoints.
	views, err := svc.ListEndpoints(ctx, linCaller)
	if err != nil || len(views) != 1 || views[0].Keys[0].Hash != "" {
		t.Fatalf("non-admin endpoint list wrong: %+v %v", views, err)
	}

	// Key revoke removes access.
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "key-revoke", Revision: rev, KeyID: views[0].Keys[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, rawKey); err == nil {
		t.Fatal("revoked endpoint key still authenticates")
	}

	// Disable stops traffic, rollback restores previous; worker target key
	// rotation requires a worker and a key.
	state, _ := svc.store.Load(ctx)
	rev = state.Endpoints["support"].Revision
	res, err = svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Revision: rev, Version: "v1.0.1", Target: "remote-a"})
	if err != nil {
		t.Fatal(err)
	}
	rev = res["revision"].(string)
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Revision: rev, Version: "v1.0.1"}); err != nil {
		t.Fatal(err)
	}
	state, _ = svc.store.Load(ctx)
	rev = state.Endpoints["support"].Revision
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "disable", Revision: rev}); err != nil {
		t.Fatal(err)
	}
	state, _ = svc.store.Load(ctx)
	if state.Endpoints["support"].Enabled {
		t.Fatal("endpoint still enabled after disable")
	}
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "rollback", Revision: state.Endpoints["support"].Revision}); err != nil {
		t.Fatal(err)
	}
	state, _ = svc.store.Load(ctx)
	if !state.Endpoints["support"].Enabled || state.Endpoints["support"].Active != "v1.0.0" {
		t.Fatalf("rollback did not restore v1.0.0: %+v", state.Endpoints["support"])
	}
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Revision: state.Endpoints["support"].Revision, Version: "v1.1.0", Worker: "w1", WorkerKey: "wk"}); err != nil {
		t.Fatal(err)
	}
	state, _ = svc.store.Load(ctx)
	if state.Endpoints["support"].Versions[len(state.Endpoints["support"].Versions)-1].WorkerKeyRef == "" {
		t.Fatal("worker key ref not stored")
	}
	rawState, _ := json.Marshal(state)
	if strings.Contains(string(rawState), "\"wk\"") || strings.Contains(string(rawState), ":\"wk\"") {
		t.Fatalf("worker key leaked into state document: %s", rawState)
	}
	secret, err := svc.Secrets.Get(ctx, state.Endpoints["support"].Versions[len(state.Endpoints["support"].Versions)-1].WorkerKeyRef)
	if err != nil || secret != "wk" {
		t.Fatalf("worker key not stored in secret store: %q %v", secret, err)
	}
	// GET view must never leak worker keys or key hashes.
	adminView, err := svc.ListEndpoints(ctx, adminCaller)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(adminView)
	if strings.Contains(string(raw), "wk") || strings.Contains(string(raw), "hash") {
		t.Fatalf("endpoint view leaked write-only secrets: %s", raw)
	}
}

func TestMCPToolGrants(t *testing.T) {
	ctx := context.Background()
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method != "tools/list" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"write"},{"name":"echo"}]}}`))
	}))
	defer mcpServer.Close()

	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
	).Build()
	store := ossfake.NewMemory()
	doc, _ := json.Marshal(map[string]any{"name": "docs", "url": mcpServer.URL, "transport": "http"})
	if err := store.PutObject(ctx, "mcp-servers/docs.json", doc); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Enabled: true}, NewMemoryStore(), k8s, "default", "")
	svc.OSS = store

	tools, err := svc.MCPTools(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0] != "echo" || tools[1] != "write" {
		t.Fatalf("unexpected tools: %v", tools)
	}
	if _, err := svc.MCPTools(ctx, "missing"); errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("expected 404, got %v", err)
	}
	if _, err := svc.MCPGrant(ctx, "docs", "w1", "", []string{"unknown"}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected unknown tool 400, got %v", err)
	}
	policy, err := svc.MCPGrant(ctx, "docs", "w1", "", []string{"echo"})
	if err != nil {
		t.Fatal(err)
	}
	if policy.Revision == "" || len(policy.Tools) != 1 || policy.Tools[0] != "echo" {
		t.Fatalf("unexpected policy: %+v", policy)
	}
	if _, err := svc.MCPGrant(ctx, "docs", "w1", "stale", []string{"echo", "write"}); errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("expected revision conflict, got %v", err)
	}
	policy, err = svc.MCPGrant(ctx, "docs", "w1", policy.Revision, []string{"echo", "write"})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := svc.MCPPolicies(ctx)
	if err != nil || len(listed) != 1 || len(listed[0].Tools) != 2 {
		t.Fatalf("unexpected policies: %+v %v", listed, err)
	}
	revoked, err := svc.MCPGrant(ctx, "docs", "w1", policy.Revision, []string{})
	if err != nil || len(revoked.Tools) != 0 {
		t.Fatalf("revoke failed: %+v %v", revoked, err)
	}
	res, err := svc.Resources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Targets["docs"] != "mcp" {
		t.Fatalf("mcp target missing: %+v", res.Targets)
	}
}

func TestCloudRemoteImageAndAutoscale(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)

	info, err := svc.CloudInfo(ctx)
	if err != nil || info.VPCs == nil || info.Hosting != "managed" {
		t.Fatalf("unexpected cloud info: %+v %v", info, err)
	}
	vpc, err := svc.CreateVPC(ctx, VPCRequest{Name: "prod", CIDR: "10.10.0.0/16", Region: "local"})
	if err != nil || vpc.ID == "" || vpc.Status != "connected" {
		t.Fatalf("create vpc: %+v %v", vpc, err)
	}
	if _, err := svc.CreateVPC(ctx, VPCRequest{Name: "prod", CIDR: "10.0.0.0/8"}); errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("expected duplicate vpc conflict, got %v", err)
	}
	if _, err := svc.CreateVPC(ctx, VPCRequest{Name: "bad", CIDR: "nope"}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected invalid cidr, got %v", err)
	}
	if conn, err := svc.VPCConnectivity(ctx, vpc.ID); err != nil || conn["status"] != "connected" {
		t.Fatalf("connectivity: %+v %v", conn, err)
	}

	agent, err := svc.RegisterRemoteAgent(ctx, RemoteAgentRequest{Name: "legacy-a", Runtime: "openclaw", Endpoint: "https://agent.example/v1", Token: "secret", VPCID: vpc.ID})
	if err != nil || agent.Token != "" || !agent.KeepRuntime {
		t.Fatalf("register remote agent: %+v %v", agent, err)
	}
	if _, err := svc.RegisterRemoteAgent(ctx, RemoteAgentRequest{Name: "bad", Endpoint: "ftp://x"}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected invalid endpoint, got %v", err)
	}
	image, err := svc.RegisterImage(ctx, ImageRequest{Name: "coder", Image: "registry.example/coder@sha256:deadbeef", Endpoint: "https://coder.example/v1"})
	if err != nil || image.Digest != "sha256:deadbeef" {
		t.Fatalf("register image: %+v %v", image, err)
	}
	res, err := svc.Resources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Targets["legacy-a"] != "remote" || res.Targets["coder"] != "managed" {
		t.Fatalf("registered targets missing: %+v", res.Targets)
	}

	status, err := svc.GetAutoscale(ctx)
	if err != nil || status.Policy.MaxWorkers == 0 {
		t.Fatalf("autoscale status: %+v %v", status, err)
	}
	if _, err := svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 1, MaxWorkers: 2, TargetConcurrency: 2, ScaleIntervalSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutAutoscale(ctx, AutoscalePolicy{MinWorkers: 3, MaxWorkers: 2}); errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("expected invalid autoscale range, got %v", err)
	}
	if err := svc.DeleteVPC(ctx, vpc.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteRemoteAgent(ctx, "legacy-a"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteImage(ctx, "coder"); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPHandlerContracts(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	h := NewHandler(svc)

	// /options is public.
	rec := httptest.NewRecorder()
	h.Options(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/options", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"wecom":true`) {
		t.Fatalf("options: %d %s", rec.Code, rec.Body.String())
	}

	// Scoped routes filter by caller level: non-admin reads are allowed but
	// only return the caller's own organization/resources scope.
	nonAdmin := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/organization", nil).WithContext(context.WithValue(ctx, authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Username: "u"}))
	rec = httptest.NewRecorder()
	h.Organization(rec, nonAdmin)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected scoped 200 for non-admin, got %d", rec.Code)
	}
	var scopedOrg Organization
	if err := json.Unmarshal(rec.Body.Bytes(), &scopedOrg); err != nil || len(scopedOrg.Members) != 0 || len(scopedOrg.Rules) != 0 || scopedOrg.Departments == nil {
		t.Fatalf("scoped organization leaked data: %s", rec.Body.String())
	}
	// Organization writes remain administrator-only.
	previewNonAdmin := httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/organization/preview", strings.NewReader(`{"rules":null}`)).WithContext(context.WithValue(ctx, authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Username: "u"}))
	rec = httptest.NewRecorder()
	h.OrganizationPreview(rec, previewNonAdmin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin preview, got %d", rec.Code)
	}
	adminReq := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/organization", nil).WithContext(adminCtx())
	rec = httptest.NewRecorder()
	h.Organization(rec, adminReq)
	if rec.Code != 200 {
		t.Fatalf("expected 200 for admin, got %d %s", rec.Code, rec.Body.String())
	}
	var org Organization
	if err := json.Unmarshal(rec.Body.Bytes(), &org); err != nil || org.Departments == nil || org.Members == nil || org.Rules == nil {
		t.Fatalf("organization payload shape: %s", rec.Body.String())
	}

	// Preview accepts null rules.
	body := strings.NewReader(`{"rules":null}`)
	previewReq := httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/organization/preview", body).WithContext(adminCtx())
	rec = httptest.NewRecorder()
	h.OrganizationPreview(rec, previewReq)
	if rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	var plan Plan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || plan.Total != 3 || plan.Changes == nil {
		t.Fatalf("plan shape: %s", rec.Body.String())
	}

	// Sessions token endpoint returns token + expires.
	tokenReq := httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/session/token", nil).WithContext(context.WithValue(ctx, authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}))
	tokenReq.Header.Set("Authorization", "Bearer not-an-enterprise-token")
	rec = httptest.NewRecorder()
	h.SessionToken(rec, tokenReq)
	if rec.Code != 200 {
		t.Fatalf("session token: %d %s", rec.Code, rec.Body.String())
	}
	var tok struct {
		Token   string `json:"token"`
		Expires string `json:"expires"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tok); err != nil || !strings.HasPrefix(tok.Token, "ates_") || tok.Expires == "" {
		t.Fatalf("token payload: %s", rec.Body.String())
	}
}

func TestWeComLoginFlow(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	rules := []Rule{{DepartmentID: 1, PermissionLevel: 1}}
	plan, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan.Revision, &rules, false); err != nil {
		t.Fatal(err)
	}
	// StartLogin returns the mock authorize URL, valid state and callback
	// ticket exchange.
	target, err := svc.StartLogin("http://controller/api/v1/enterprise/wecom/callback")
	if err != nil || !strings.Contains(target, "mock/authorize?state=") {
		t.Fatalf("unexpected authorize url: %q %v", target, err)
	}
	state := strings.TrimPrefix(target, "/api/v1/enterprise/wecom/mock/authorize?state=")
	if !svc.ValidLoginState(state) {
		t.Fatal("login state not tracked")
	}
	if !svc.ConsumeLoginState(state) {
		t.Fatal("login state not consumable")
	}
	if svc.ConsumeLoginState(state) {
		t.Fatal("login state must be single-use")
	}
	if _, err := svc.CompleteLogin(ctx, "mock:unknown"); err == nil {
		t.Fatal("unknown user should not log in")
	}
	ticket, err := svc.CompleteLogin(ctx, "mock:lin")
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := svc.ExchangeTicket(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	if payload["permissionLevel"] != 3 || payload["teams"] == nil {
		t.Fatalf("unexpected payload for unprivileged member: %+v", payload)
	}
}

func TestWeComHTTPHandshake(t *testing.T) {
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

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/wecom/login", nil)
	req.Host = "agents.test"
	req.Header.Set("X-Forwarded-Proto", "https")
	h.WeComLogin(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/api/v1/enterprise/wecom/mock/authorize?state=") {
		t.Fatalf("unexpected login redirect: %q", loc)
	}
	state := strings.TrimPrefix(loc, "/api/v1/enterprise/wecom/mock/authorize?state=")

	rec = httptest.NewRecorder()
	h.WeComMockAuthorize(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/wecom/mock/authorize?state="+state+"&user=lin", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("mock authorize: %d %s", rec.Code, rec.Body.String())
	}
	callback := rec.Header().Get("Location")
	if !strings.Contains(callback, "code=mock%3Alin") {
		t.Fatalf("unexpected callback redirect: %q", callback)
	}

	rec = httptest.NewRecorder()
	h.WeComCallback(rec, httptest.NewRequest(http.MethodGet, callback, nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/dashboard/api/auth/wecom" {
		t.Fatalf("callback: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	var ticket string
	for _, c := range cookies {
		if c.Name == "__Host-at-wecom-ticket" {
			ticket = c.Value
			if !c.HttpOnly || !c.Secure || c.MaxAge != 300 || ticketCookieMaxAge != 300 {
				t.Fatalf("ticket cookie flags: %+v", c)
			}
		}
	}
	if !ticketPattern.MatchString(ticket) {
		t.Fatalf("ticket value: %q", ticket)
	}

	rec = httptest.NewRecorder()
	exchangeReq := httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/wecom/exchange", strings.NewReader(`{"ticket":"`+ticket+`"}`))
	h.WeComExchange(rec, exchangeReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Name            string   `json:"name"`
		MatrixUserID    string   `json:"matrixUserId"`
		Token           string   `json:"token"`
		PermissionLevel int      `json:"permissionLevel"`
		Teams           []string `json:"teams"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Name != "wecom-lin-2f48b8" || payload.PermissionLevel != 2 || len(payload.Teams) != 1 || payload.MatrixUserID != "@wecom-lin-2f48b8:test.local" {
		t.Fatalf("unexpected exchange payload: %+v", payload)
	}

	// Matrix proxy mock while the session has no Matrix token.
	rec = httptest.NewRecorder()
	matrixReq := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil)
	matrixReq.Header.Set("Authorization", "Bearer "+payload.Token)
	h.MatrixProxy(rec, matrixReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "next_batch") {
		t.Fatalf("matrix mock: %d %s", rec.Code, rec.Body.String())
	}

	// Logout revokes the session and the token stops resolving.
	rec = httptest.NewRecorder()
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+payload.Token)
	h.Logout(rec, logoutReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := svc.Authenticate(ctx, payload.Token); err == nil {
		t.Fatal("session token still valid after logout")
	}
	if !strings.HasPrefix(payload.Token, "ates_") {
		t.Fatal("payload token is not an enterprise token")
	}
	if _, _, err := svc.ExchangeTicket(ctx, ticket); err == nil {
		t.Fatal("ticket must be single-use across HTTP exchange")
	}
}

func TestOffboardedMemberSessionIsRejected(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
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
	payload, session, err := svc.ExchangeTicket(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	token := payload["token"].(string)
	identity, err := svc.Authenticate(ctx, token)
	if err != nil || identity.Role != authpkg.RoleAdmin {
		t.Fatalf("expected admin session before offboarding: %+v err=%v", identity, err)
	}
	apiSession, err := svc.IssueAPIToken(identity, token)
	if err != nil {
		t.Fatal(err)
	}

	// Directory drops wecom-admin and the sync offboards the member.
	svc.dir = &mutableDirectory{
		departments: []Department{{ID: 1, ParentID: 0, Name: "总部"}, {ID: 2, ParentID: 1, Name: "产品与研发"}, {ID: 3, ParentID: 1, Name: "运营"}},
		users: []Identity{
			{UserID: "lin", Name: "林晓", MainDepartment: 2, Active: true},
			{UserID: "chen", Name: "陈默", MainDepartment: 3, Active: true},
		},
	}
	plan2, err := svc.Preview(ctx, &rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan2.Revision, &rules, true); err != nil {
		t.Fatal(err)
	}
	var human v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: "wecom-wecom-admin-4d98f6", Namespace: "default"}, &human); !apierrors.IsNotFound(err) {
		t.Fatalf("expected offboarded Human CR to be deleted, got %v", err)
	}
	if _, err := svc.Authenticate(ctx, token); err == nil {
		t.Fatal("offboarded member browser token still authenticates")
	}
	if _, err := svc.Authenticate(ctx, apiSession.Token); err == nil {
		t.Fatal("offboarded member derived API token still authenticates")
	}
	for _, view := range svc.ListSessions() {
		if view.ID == session.ID || view.ID == apiSession.ID {
			t.Fatalf("offboarded member session still listed: %+v", view)
		}
	}

	// Even if a Human CR is removed outside sync, the session is rejected.
	rules2 := []Rule{{DepartmentID: 2, PermissionLevel: 1}}
	plan3, err := svc.Preview(ctx, &rules2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Sync(ctx, plan3.Revision, &rules2, true); err != nil {
		t.Fatal(err)
	}
	ticketLin, err := svc.CompleteLogin(ctx, "mock:lin")
	if err != nil {
		t.Fatal(err)
	}
	payloadLin, _, err := svc.ExchangeTicket(ctx, ticketLin)
	if err != nil {
		t.Fatal(err)
	}
	linToken := payloadLin["token"].(string)
	if _, err := svc.Authenticate(ctx, linToken); err != nil {
		t.Fatalf("expected active lin session: %v", err)
	}
	if err := k8s.Delete(ctx, &v1beta1.Human{ObjectMeta: metav1.ObjectMeta{Name: "wecom-lin-2f48b8", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, linToken); err == nil {
		t.Fatal("token still authenticates after Human CR was removed")
	}
}

func TestControllerAdminAPITokenKeepsAdminRole(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	sess, err := svc.IssueAPIToken(caller, "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.PermissionLevel != 1 {
		t.Fatalf("expected admin permission level 1, got %d", sess.PermissionLevel)
	}
	identity, err := svc.Authenticate(ctx, sess.Token)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Role != authpkg.RoleAdmin || identity.HumanPermissionLevel != 1 {
		t.Fatalf("expected admin identity, got %+v", identity)
	}
}

func TestEndpointPublishHealthPreflight(t *testing.T) {
	ctx := context.Background()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL + "/v1/chat/completions"
	dead.Close()
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer live.Close()
	cfg := Config{
		Enabled: true,
		Targets: map[string]TargetConfig{
			"dead-remote": {Kind: "remote", URL: deadURL},
			"live-remote": {Kind: "remote", URL: live.URL},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	staged, err := svc.MutateEndpoint(ctx, "dead-ep", EndpointRequest{Action: "stage", Version: "v0.1", Target: "dead-remote"})
	if err != nil {
		t.Fatal(err)
	}
	deadRevision := staged["revision"].(string)
	_, err = svc.MutateEndpoint(ctx, "dead-ep", EndpointRequest{Action: "publish", Version: "v0.1", Revision: deadRevision})
	if err == nil {
		t.Fatal("publish succeeded against an unreachable target")
	}
	if status := errorStatus(t, err); status != http.StatusBadRequest {
		t.Fatalf("expected 400 for unhealthy target, got %d", status)
	}
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ep := state.Endpoints["dead-ep"]; ep == nil || ep.Active != "" {
		t.Fatalf("unhealthy publish must not activate version: %+v", ep)
	}

	stagedLive, err := svc.MutateEndpoint(ctx, "live-ep", EndpointRequest{Action: "stage", Version: "v0.1", Target: "live-remote"})
	if err != nil {
		t.Fatal(err)
	}
	liveRevision := stagedLive["revision"].(string)
	if _, err := svc.MutateEndpoint(ctx, "live-ep", EndpointRequest{Action: "publish", Version: "v0.1", Revision: liveRevision}); err != nil {
		t.Fatalf("publish against healthy target failed: %v", err)
	}
	list, err := svc.ListEndpoints(ctx, admin)
	if err != nil || len(list) != 2 {
		t.Fatalf("unexpected endpoint list: %+v err=%v", list, err)
	}
}

func TestAutoscaleReportsActiveRequests(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			return
		}
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()
	cfg := Config{
		Enabled: true,
		Targets: map[string]TargetConfig{
			"slow-remote": {Kind: "remote", URL: upstream.URL},
		},
	}
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	svc := NewService(cfg, NewMemoryStore(), k8s, "default", "")
	staged, err := svc.MutateEndpoint(ctx, "slow-ep", EndpointRequest{Action: "stage", Version: "v0.1", Target: "slow-remote"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MutateEndpoint(ctx, "slow-ep", EndpointRequest{Action: "publish", Version: "v0.1", Revision: staged["revision"].(string)}); err != nil {
		t.Fatal(err)
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ChatCompletions(ctx, "slow-ep", []byte(`{"messages":[{"role":"user","content":"hi"}]}`), admin)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request did not start")
	}
	status, err := svc.GetAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.ActiveRequests != 1 {
		t.Fatalf("expected activeRequests=1 while in flight, got %+v", status)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	status, err = svc.GetAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.ActiveRequests != 0 {
		t.Fatalf("expected activeRequests=0 after completion, got %+v", status)
	}
}
