package enterprise

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnterpriseScopedPermissions(t *testing.T) {
	ctx := context.Background()
	w2Annotations := map[string]string{"agentteams.io/worker-api-domain": ""}
	svc, k8s := testService(t,
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "default"},
			Spec: v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{
				{Name: "w1", Role: "member"},
			}},
		},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default", Labels: map[string]string{"agentteams.io/team": "ops"}}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: "default", Annotations: w2Annotations}},
	)
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state.Departments = []Department{{ID: 1, ParentID: 0, Name: "总部"}, {ID: 2, ParentID: 1, Name: "研发"}}
	state.Members = []Member{
		{Human: "wecom-lin", UserID: "lin", DepartmentID: 2, PermissionLevel: 2, Teams: []string{"ops"}, Active: true, Name: "林晓"},
		{Human: "wecom-chen", UserID: "chen", DepartmentID: 3, PermissionLevel: 3, Workers: []string{"w2"}, Active: true, Name: "陈默"},
	}
	state.Rules = []Rule{{DepartmentID: 2, Teams: []string{"ops"}}}
	state.Policies = []ToolPolicy{
		{Server: "docs", Worker: "w1", Tools: []string{"echo"}, Revision: "r1"},
		{Server: "docs", Worker: "w2", Tools: []string{"write"}, Revision: "r2"},
	}
	if err := svc.store.Save(ctx, state); err != nil {
		t.Fatal(err)
	}

	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	l2 := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "wecom-lin", HumanPermissionLevel: 2, Teams: []string{"ops"}}
	l3 := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "wecom-chen", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w2"}}

	// Organization: admin sees all; L2/L3 only their own member and no rules.
	fullOrg, err := svc.OrganizationFor(ctx, admin)
	if err != nil || len(fullOrg.Members) != 2 || len(fullOrg.Rules) != 1 {
		t.Fatalf("admin organization: %+v %v", fullOrg, err)
	}
	l2Org, err := svc.OrganizationFor(ctx, l2)
	if err != nil || len(l2Org.Members) != 1 || l2Org.Members[0].Human != "wecom-lin" || len(l2Org.Rules) != 0 || l2Org.PendingRules != nil {
		t.Fatalf("L2 organization scope leaked: %+v %v", l2Org, err)
	}
	l3Org, err := svc.OrganizationFor(ctx, l3)
	if err != nil || len(l3Org.Members) != 1 || l3Org.Members[0].Human != "wecom-chen" {
		t.Fatalf("L3 organization scope: %+v %v", l3Org, err)
	}

	// Resources: L2 sees their team and team worker only; L3 sees assigned worker only.
	l2Res, err := svc.ResourcesFor(ctx, l2)
	if err != nil || len(l2Res.Teams) != 1 || len(l2Res.Workers) != 1 || l2Res.Workers[0].Name != "w1" || len(l2Res.DeployTargets) != 0 {
		t.Fatalf("L2 resources scope: %+v %v", l2Res, err)
	}
	l3Res, err := svc.ResourcesFor(ctx, l3)
	if err != nil || len(l3Res.Workers) != 1 || l3Res.Workers[0].Name != "w2" {
		t.Fatalf("L3 resources scope: %+v %v", l3Res, err)
	}
	adminRes, err := svc.ResourcesFor(ctx, admin)
	if err != nil || len(adminRes.Workers) != 2 || adminRes.Targets["remote-a"] != "remote" {
		t.Fatalf("admin resources: %+v %v", adminRes, err)
	}

	// MCP policies: scoped callers only see policies for visible workers.
	l2Policies, err := svc.MCPPoliciesFor(ctx, l2)
	if err != nil || len(l2Policies) != 1 || l2Policies[0].Worker != "w1" {
		t.Fatalf("L2 mcp policies: %+v %v", l2Policies, err)
	}
	l3Policies, err := svc.MCPPoliciesFor(ctx, l3)
	if err != nil || len(l3Policies) != 1 || l3Policies[0].Worker != "w2" {
		t.Fatalf("L3 mcp policies: %+v %v", l3Policies, err)
	}
	adminPolicies, err := svc.MCPPoliciesFor(ctx, admin)
	if err != nil || len(adminPolicies) != 2 {
		t.Fatalf("admin mcp policies: %+v %v", adminPolicies, err)
	}
	_ = k8s
}

func TestEnterpriseAuditRecordsMutations(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	svc, _ := testService(t)
	svc.Audit = audit.NewClient(store)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin", HumanPermissionLevel: 1}
	svc.RecordAudit(ctx, admin, "enterprise_mcp_grant", "docs/w1", "tools=echo")
	key := "audit/" + time.Now().UTC().Format("2006-01-02") + ".jsonl"
	raw, err := store.GetObject(ctx, key)
	if err != nil {
		t.Fatalf("audit object missing: %v", err)
	}
	if !strings.Contains(string(raw), "enterprise_mcp_grant") || !strings.Contains(string(raw), `"who":"admin"`) {
		t.Fatalf("audit event missing: %s", raw)
	}
}

func TestEnterpriseSessionsSharedAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	shared := NewMemorySessionStore()
	makeReplica := func() *Service {
		k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
		svc := NewService(Config{Enabled: true, MatrixDomain: "test.local"}, NewMemoryStore(), k8s, "default", "")
		svc.SessionStore = shared
		return svc
	}
	replicaA := makeReplica()
	replicaB := makeReplica()
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	sess, err := replicaA.IssueAPITokenContext(ctx, admin, "")
	if err != nil || sess.Token == "" {
		t.Fatalf("issue token: %+v %v", sess, err)
	}
	if _, err := replicaB.Authenticate(ctx, sess.Token); err != nil {
		t.Fatalf("replica B should authenticate shared session: %v", err)
	}
	if views := replicaB.ListSessions(); len(views) != 1 || views[0].ID != sess.ID {
		t.Fatalf("replica B sessions: %+v", views)
	}
	if !replicaB.RevokeSession(sess.ID) {
		t.Fatal("replica B should revoke shared session")
	}
	if _, err := replicaA.Authenticate(ctx, sess.Token); err == nil {
		t.Fatal("replica A accepted session revoked by replica B")
	}
}

func TestMCPProxyEnforcesToolPolicies(t *testing.T) {
	ctx := context.Background()
	calls := 0
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"write"},{"name":"echo"}]}}`))
		case "tools/call":
			calls++
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"ok"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		}
	}))
	defer mcpServer.Close()
	k8s := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: "default"}},
	).Build()
	ossStore := ossfake.NewMemory()
	doc, _ := json.Marshal(map[string]any{"name": "docs", "url": mcpServer.URL, "transport": "http"})
	if err := ossStore.PutObject(ctx, "mcp-servers/docs.json", doc); err != nil {
		t.Fatal(err)
	}
	svc := NewService(Config{Enabled: true, MCPEnabled: true}, NewMemoryStore(), k8s, "default", "")
	svc.OSS = ossStore
	if _, err := svc.MCPGrant(ctx, "docs", "w1", "", []string{"echo"}); err != nil {
		t.Fatal(err)
	}

	worker1 := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "w1"}
	worker2 := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "w2"}

	// Denied tool call is blocked before reaching the MCP server.
	body := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"write","arguments":{}}}`)
	resp, status, err := svc.MCPProxy(ctx, worker1, "docs", "", body)
	if err != nil || status != http.StatusForbidden || !strings.Contains(string(resp), `"code":-32003`) {
		t.Fatalf("denied tool call: status=%d resp=%s err=%v", status, resp, err)
	}
	if calls != 0 {
		t.Fatalf("denied call reached MCP server: %d", calls)
	}
	// Granted tool call proceeds.
	body = []byte(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	resp, status, err = svc.MCPProxy(ctx, worker1, "docs", "", body)
	if err != nil || status != http.StatusOK || calls != 1 {
		t.Fatalf("allowed tool call: status=%d resp=%s err=%v calls=%d", status, resp, err, calls)
	}
	// tools/list is filtered to granted tools.
	body = []byte(`{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{}}`)
	resp, status, err = svc.MCPProxy(ctx, worker1, "docs", "", body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("tools/list: status=%d resp=%s err=%v", status, resp, err)
	}
	var envelope struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp, &envelope); err != nil || len(envelope.Result.Tools) != 1 || envelope.Result.Tools[0].Name != "echo" {
		t.Fatalf("filtered tools list: %s err=%v", resp, err)
	}
	// Worker without any policy is denied by default and cannot call another worker's grant.
	body = []byte(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	_, status, err = svc.MCPProxy(ctx, worker2, "docs", "", body)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("ungranted worker: status=%d err=%v", status, err)
	}
}

func TestAutoscaleExecutorScalesWorkers(t *testing.T) {
	ctx := context.Background()
	sleeping := "Sleeping"
	svc, k8s := testService(t,
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: "default"}, Spec: v1beta1.WorkerSpec{State: &sleeping}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w3", Namespace: "default"}, Spec: v1beta1.WorkerSpec{State: &sleeping}},
	)
	if _, err := svc.PutAutoscale(ctx, AutoscalePolicy{Enabled: true, MinWorkers: 1, MaxWorkers: 3, TargetConcurrency: 2, ScaleIntervalSeconds: 30}); err != nil {
		t.Fatal(err)
	}
	svc.activeRequests.Store(3)
	status, err := svc.EvaluateAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredWorkers != 2 || status.Workers != 2 || !status.Applied || status.Scaled != 1 {
		t.Fatalf("scale up status: %+v", status)
	}
	var w2 v1beta1.Worker
	if err := k8s.Get(ctx, client.ObjectKey{Name: "w2", Namespace: "default"}, &w2); err != nil || w2.Spec.DesiredState() != "Running" {
		t.Fatalf("w2 should be woken: state=%s err=%v", w2.Spec.DesiredState(), err)
	}
	svc.activeRequests.Store(0)
	status, err = svc.EvaluateAutoscale(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.DesiredWorkers != 1 || status.Workers != 1 || status.Scaled != 1 {
		t.Fatalf("scale down status: %+v", status)
	}
	var running int
	var list v1beta1.WorkerList
	if err := k8s.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	for i := range list.Items {
		if list.Items[i].Spec.DesiredState() == "Running" {
			running++
		}
	}
	if running != 1 {
		t.Fatalf("running workers = %d, want 1", running)
	}
}

func TestEndpointReusesWorkerPublicationKeyViaGateway(t *testing.T) {
	ctx := context.Background()
	var gotHost, gotAuth string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"gateway-ok"},"finish_reason":"stop"}]}`))
	}))
	defer gateway.Close()
	svc, _ := testService(t, &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "w1",
			Namespace:   "default",
			Annotations: map[string]string{v1beta1.WorkerAPIDomain: "w1.localhost"},
		},
	})
	if err := svc.SaveWorkerAPIKey(ctx, "w1", "atw_published_key"); err != nil {
		t.Fatal(err)
	}
	svc.WorkerInvoker = GatewayWorkerInvoker{
		Client:     svc.client,
		Namespace:  "default",
		GatewayURL: gateway.URL,
		Secrets:    svc.Secrets,
		HTTP:       gateway.Client(),
	}
	staged, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Version: "v1", Worker: "w1"})
	if err != nil {
		t.Fatalf("stage without manual workerKey: %v", err)
	}
	published, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Version: "v1", Revision: staged["revision"].(string)})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	_ = published
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	out, code, err := svc.ChatCompletions(ctx, "support", []byte(`{"model":"support","messages":[{"role":"user","content":"hi"}]}`), admin)
	if err != nil || code != http.StatusOK || !strings.Contains(string(out), "gateway-ok") {
		t.Fatalf("gateway invocation: code=%d out=%s err=%v", code, out, err)
	}
	if gotHost != "w1.localhost" || gotAuth != "Bearer atw_published_key" {
		t.Fatalf("gateway request host=%q auth=%q", gotHost, gotAuth)
	}
}

func TestRemoteAgentTokenStoredInSecretStore(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	if _, err := svc.RegisterRemoteAgent(ctx, RemoteAgentRequest{Name: "ra1", Endpoint: "https://agent.example/v1", Token: "ra-secret"}); err != nil {
		t.Fatal(err)
	}
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(state)
	if strings.Contains(string(raw), "ra-secret") {
		t.Fatalf("remote agent token persisted in state document: %s", raw)
	}
	if len(state.RemoteAgents) != 1 || state.RemoteAgents[0].TokenRef == "" {
		t.Fatalf("missing secret reference: %+v", state.RemoteAgents)
	}
	target, err := svc.findTarget(ctx, state, "ra1")
	if err != nil || target.Token != "ra-secret" {
		t.Fatalf("resolve remote token: %+v %v", target, err)
	}
}
