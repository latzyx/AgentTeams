package enterprise

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func sharingTestService(t *testing.T) *Service {
	t.Helper()
	svc, _ := testService(t,
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "sales", Namespace: "default"},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "default"},
			Spec: v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{
				{Name: "w1", Role: "member"},
			}},
		},
		&v1beta1.Team{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"},
		},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w2", Namespace: "default"}},
	)
	ctx := context.Background()
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state.Departments = []Department{{ID: 1, ParentID: 0, Name: "总部"}, {ID: 2, ParentID: 1, Name: "销售"}}
	state.Members = []Member{
		{Human: "lin", UserID: "lin", DepartmentID: 2, PermissionLevel: 2, Teams: []string{"sales"}, Active: true, Name: "林晓"},
		{Human: "chen", UserID: "chen", DepartmentID: 2, PermissionLevel: 3, Workers: []string{"w2"}, Active: true, Name: "陈默"},
		{Human: "zhou", UserID: "zhou", DepartmentID: 2, PermissionLevel: 3, Active: true, Name: "周舟"},
	}
	if err := svc.store.Save(ctx, state); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestAgentShareCRUDValidationAndScopedReads(t *testing.T) {
	ctx := context.Background()
	svc := sharingTestService(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	lin := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2, Teams: []string{"sales"}}
	chen := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "chen", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w2"}}
	zhou := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "zhou", HumanPermissionLevel: 3}

	// Input validation.
	cases := []struct {
		kind, name, team, perm string
		status                 int
	}{
		{"pod", "w2", "sales", "read", http.StatusBadRequest},
		{"worker", "Bad_Name", "sales", "read", http.StatusBadRequest},
		{"worker", "w2", "sales", "admin", http.StatusBadRequest},
		{"worker", "w2", "missing-team", "read", http.StatusBadRequest},
		{"worker", "missing-worker", "sales", "read", http.StatusNotFound},
		{"managed", "missing-agent", "sales", "read", http.StatusNotFound},
	}
	for _, tc := range cases {
		_, err := svc.CreateAgentShare(ctx, tc.kind, tc.name, tc.team, tc.perm)
		if err == nil || errorStatus(t, err) != tc.status {
			t.Fatalf("create %+v: got %v, want status %d", tc, err, tc.status)
		}
	}

	// Create two shares for the same agent and one for another team.
	workerSales, err := svc.CreateAgentShare(ctx, "worker", "w2", "sales", "read")
	if err != nil || workerSales.Revision == "" || workerSales.Permission != "read" {
		t.Fatalf("create worker share: %+v %v", workerSales, err)
	}
	if _, err := svc.CreateAgentShare(ctx, "worker", "w2", "sales", "use"); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("duplicate share should conflict: %v", err)
	}
	workerOps, err := svc.CreateAgentShare(ctx, "worker", "w2", "ops", "use")
	if err != nil {
		t.Fatal(err)
	}
	managedSales, err := svc.CreateAgentShare(ctx, "managed", "mock-image", "sales", "use")
	if err != nil {
		t.Fatalf("create managed share: %+v %v", managedSales, err)
	}

	// Admin sees every share; L2 only own team; L3 sees own assigned Worker's
	// shares plus shares to teams they belong to.
	all, err := svc.ListAgentShares(ctx, admin)
	if err != nil || len(all) != 3 {
		t.Fatalf("admin list shares: %+v %v", all, err)
	}
	linShares, err := svc.ListAgentShares(ctx, lin)
	if err != nil || len(linShares) != 2 {
		t.Fatalf("L2 list shares: %+v %v", linShares, err)
	}
	for _, share := range linShares {
		if share.Team != "sales" {
			t.Fatalf("L2 saw another team's share: %+v", share)
		}
	}
	chenShares, err := svc.ListAgentShares(ctx, chen)
	if err != nil || len(chenShares) != 2 {
		t.Fatalf("L3 list shares for own worker: %+v %v", chenShares, err)
	}
	for _, share := range chenShares {
		if share.AgentKind != "worker" || share.AgentName != "w2" {
			t.Fatalf("L3 saw a share outside own worker scope: %+v", share)
		}
	}
	zhouShares, err := svc.ListAgentShares(ctx, zhou)
	if err != nil || len(zhouShares) != 0 {
		t.Fatalf("unscoped L3 saw shares: %+v %v", zhouShares, err)
	}

	// Shares of one agent are filtered to the caller's scope.
	adminAgentShares, err := svc.SharesForAgent(ctx, admin, "worker", "w2")
	if err != nil || len(adminAgentShares) != 2 {
		t.Fatalf("admin agent shares: %+v %v", adminAgentShares, err)
	}
	linAgentShares, err := svc.SharesForAgent(ctx, lin, "worker", "w2")
	if err != nil || len(linAgentShares) != 1 || linAgentShares[0].Team != "sales" {
		t.Fatalf("L2 agent shares leaked: %+v %v", linAgentShares, err)
	}
	if _, err := svc.SharesForAgent(ctx, lin, "worker", "Bad_Name"); err == nil || errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("invalid agent query should be 400: %v", err)
	}

	// Team shared agent lists: own team allowed, other team forbidden for L2.
	teamAgents, err := svc.SharedAgentsForTeam(ctx, lin, "sales")
	if err != nil || len(teamAgents) != 2 {
		t.Fatalf("team shared agents: %+v %v", teamAgents, err)
	}
	if _, err := svc.SharedAgentsForTeam(ctx, lin, "ops"); err == nil || errorStatus(t, err) != http.StatusForbidden {
		t.Fatalf("L2 read another team's agents: %v", err)
	}
	adminOps, err := svc.SharedAgentsForTeam(ctx, admin, "ops")
	if err != nil || len(adminOps) != 1 || adminOps[0].AgentName != "w2" {
		t.Fatalf("admin team shared agents: %+v %v", adminOps, err)
	}

	// Update requires the current revision; delete requires the new revision.
	updated, err := svc.UpdateAgentShare(ctx, "worker", "w2", "sales", "use", workerSales.Revision)
	if err != nil || updated.Permission != "use" || updated.Revision == workerSales.Revision {
		t.Fatalf("update share: %+v %v", updated, err)
	}
	if _, err := svc.UpdateAgentShare(ctx, "worker", "w2", "sales", "read", workerSales.Revision); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("stale update revision: %v", err)
	}
	if _, err := svc.UpdateAgentShare(ctx, "worker", "w2", "sales", "read", ""); err == nil || errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("missing update revision: %v", err)
	}
	if _, err := svc.UpdateAgentShare(ctx, "worker", "missing", "sales", "read", "share-x"); err == nil || errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("missing share update: %v", err)
	}
	if err := svc.DeleteAgentShare(ctx, "worker", "w2", "sales", workerSales.Revision); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("stale delete revision: %v", err)
	}
	if err := svc.DeleteAgentShare(ctx, "worker", "w2", "sales", updated.Revision); err != nil {
		t.Fatalf("delete share: %v", err)
	}
	if err := svc.DeleteAgentShare(ctx, "worker", "w2", "sales", updated.Revision); err == nil || errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("delete missing share: %v", err)
	}
	remaining, err := svc.SharesForAgent(ctx, admin, "worker", "w2")
	if err != nil || len(remaining) != 1 || remaining[0].Team != "ops" || remaining[0].Revision != workerOps.Revision {
		t.Fatalf("remaining shares after delete: %+v %v", remaining, err)
	}
}

func TestAgentSharingEffectiveAccessResourcesEndpointsAndMCP(t *testing.T) {
	ctx := context.Background()
	svc := sharingTestService(t)
	lin := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2, Teams: []string{"sales"}}
	chen := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "chen", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w2"}}
	zhou := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "zhou", HumanPermissionLevel: 3}

	// Existing team worker w1 stays visible; no shares yet.
	before, err := svc.ResourcesFor(ctx, lin)
	if err != nil || len(before.Workers) != 0 || len(before.SharedAgents) != 0 {
		t.Fatalf("baseline sales resources: %+v %v", before, err)
	}
	// Give sales an existing worker to prove shares only add, never narrow.
	team := &v1beta1.Team{}
	if err := svc.client.Get(ctx, client.ObjectKey{Name: "sales", Namespace: "default"}, team); err != nil {
		t.Fatal(err)
	}
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{{Name: "w1", Role: "member"}}
	if err := svc.client.Update(ctx, team); err != nil {
		t.Fatal(err)
	}
	before, err = svc.ResourcesFor(ctx, lin)
	if err != nil || len(before.Workers) != 1 || before.Workers[0].Name != "w1" || before.Workers[0].Shared {
		t.Fatalf("existing team worker visibility: %+v %v", before, err)
	}

	// Publish an Endpoint backed by the managed Agent with no department ACL.
	staged, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"support","messages":[{"role":"user","content":"hi"}]}`)
	if _, code, _ := svc.ChatCompletions(ctx, "support", body, lin); code != http.StatusForbidden {
		t.Fatalf("unshared endpoint should be forbidden, got %d", code)
	}

	// Read share: visible in resources, but endpoint invocation and MCP
	// execution stay denied.
	managedRead, err := svc.CreateAgentShare(ctx, "managed", "mock-image", "sales", "read")
	if err != nil {
		t.Fatal(err)
	}
	workerRead, err := svc.CreateAgentShare(ctx, "worker", "w2", "sales", "read")
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.ResourcesFor(ctx, lin)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Workers) != 2 {
		t.Fatalf("shared worker not listed: %+v", res.Workers)
	}
	var sharedWorker *WorkerResource
	for i := range res.Workers {
		if res.Workers[i].Name == "w2" {
			sharedWorker = &res.Workers[i]
		}
	}
	if sharedWorker == nil || !sharedWorker.Shared || sharedWorker.Permission != "read" {
		t.Fatalf("shared worker metadata: %+v", res.Workers)
	}
	if res.DeployTargets["mock-image"] != "managed" || res.Targets["mock-image"] != "managed" {
		t.Fatalf("shared managed target missing: %+v", res)
	}
	if len(res.SharedAgents) != 2 {
		t.Fatalf("shared agents list: %+v", res.SharedAgents)
	}
	if _, code, _ := svc.ChatCompletions(ctx, "support", body, lin); code != http.StatusForbidden {
		t.Fatalf("read share must not invoke endpoint, got %d", code)
	}
	eps, err := svc.ListEndpoints(ctx, lin)
	if err != nil || len(eps) != 0 {
		t.Fatalf("read share listed endpoint: %+v %v", eps, err)
	}

	// MCP proxy: grant echo to w2 and set up an MCP server registry entry.
	mcpCalls := 0
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo"}]}}`))
		default:
			mcpCalls++
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"ok"}]}}`))
		}
	}))
	defer mcpServer.Close()
	ossStore := ossfake.NewMemory()
	doc, _ := json.Marshal(map[string]any{"name": "docs", "url": mcpServer.URL})
	if err := ossStore.PutObject(ctx, "mcp-servers/docs.json", doc); err != nil {
		t.Fatal(err)
	}
	svc.OSS = ossStore
	if _, err := svc.MCPGrant(ctx, "docs", "w2", "", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	toolCall := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	if _, code, err := svc.MCPProxy(ctx, lin, "docs", "w2", toolCall); err == nil || code != http.StatusForbidden {
		t.Fatalf("read share executed MCP tool: code=%d err=%v", code, err)
	}
	if mcpCalls != 0 {
		t.Fatalf("read share reached MCP server: %d", mcpCalls)
	}
	// Shared policies are readable for the shared worker.
	policies, err := svc.MCPPoliciesFor(ctx, lin)
	if err != nil || len(policies) != 1 || policies[0].Worker != "w2" {
		t.Fatalf("shared worker policies: %+v %v", policies, err)
	}
	// Existing L3 access to w2 is not narrowed by a read share.
	if _, code, err := svc.MCPProxy(ctx, chen, "docs", "w2", toolCall); err != nil || code != http.StatusOK {
		t.Fatalf("existing L3 access narrowed by read share: code=%d err=%v", code, err)
	}
	if mcpCalls != 1 {
		t.Fatalf("existing access did not reach MCP server: %d", mcpCalls)
	}

	// Promote both shares to use: endpoint and MCP proxy become usable.
	if _, err := svc.UpdateAgentShare(ctx, "managed", "mock-image", "sales", "use", managedRead.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateAgentShare(ctx, "worker", "w2", "sales", "use", workerRead.Revision); err != nil {
		t.Fatal(err)
	}
	eps, err = svc.ListEndpoints(ctx, lin)
	if err != nil || len(eps) != 1 || eps[0].Name != "support" {
		t.Fatalf("use share endpoint list: %+v %v", eps, err)
	}
	out, code, err := svc.ChatCompletions(ctx, "support", body, lin)
	if err != nil || code != http.StatusOK || !json.Valid(out) {
		t.Fatalf("shared endpoint invocation: code=%d out=%s err=%v", code, out, err)
	}
	if _, code, err := svc.MCPProxy(ctx, lin, "docs", "w2", toolCall); err != nil || code != http.StatusOK || mcpCalls != 2 {
		t.Fatalf("shared MCP invocation: code=%d calls=%d err=%v", code, mcpCalls, err)
	}
	if _, code, _ := svc.MCPProxy(ctx, zhou, "docs", "w2", toolCall); code != http.StatusForbidden {
		t.Fatalf("unshared user reached shared worker: %d", code)
	}

	// Existing team worker still visible after sharing (union semantics).
	res, err = svc.ResourcesFor(ctx, lin)
	if err != nil || len(res.Workers) != 2 {
		t.Fatalf("shared resources union: %+v %v", res, err)
	}
}

func TestAgentSharingAttributesUsageToTeamQuota(t *testing.T) {
	ctx := context.Background()
	svc := sharingTestService(t)
	lin := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2, Teams: []string{"sales"}}

	staged, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MutateEndpoint(ctx, "support", EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateAgentShare(ctx, "managed", "mock-image", "sales", "use"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateAgentShare(ctx, "worker", "w2", "sales", "use"); err != nil {
		t.Fatal(err)
	}
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "tools/list" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`))
	}))
	defer mcpServer.Close()
	ossStore := ossfake.NewMemory()
	doc, _ := json.Marshal(map[string]any{"name": "docs", "url": mcpServer.URL})
	if err := ossStore.PutObject(ctx, "mcp-servers/docs.json", doc); err != nil {
		t.Fatal(err)
	}
	svc.OSS = ossStore
	if _, err := svc.MCPGrant(ctx, "docs", "w2", "", []string{"echo"}); err != nil {
		t.Fatal(err)
	}

	qs := quota.NewService(quota.Config{Enabled: true, Org: "default", ReservationTTL: time.Hour, PolicyCacheTTL: 0}, quota.NewMemoryStore(), nil)
	svc.Quota = qs
	team := quota.Subject{Kind: quota.KindTeam, Name: "sales"}
	if _, err := qs.PutPolicy(ctx, team, []quota.Limit{
		{Dimension: quota.DimEndpointInvocations, Limit: 5, Window: quota.WindowMonth, Overage: quota.OverageWarn},
		{Dimension: quota.DimToolCalls, Limit: 5, Window: quota.WindowMonth, Overage: quota.OverageWarn},
	}, 0, "admin", "admin"); err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"model":"support","messages":[{"role":"user","content":"hi"}]}`)
	if _, code, err := svc.ChatCompletions(ctx, "support", body, lin); err != nil || code != http.StatusOK {
		t.Fatalf("shared endpoint call: code=%d err=%v", code, err)
	}
	toolCall := []byte(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	if _, code, err := svc.MCPProxy(ctx, lin, "docs", "w2", toolCall); err != nil || code != http.StatusOK {
		t.Fatalf("shared MCP call: code=%d err=%v", code, err)
	}
	status, err := qs.Status(ctx, team, "")
	if err != nil {
		t.Fatal(err)
	}
	inv := status.Dimensions[quota.DimEndpointInvocations]
	if inv.Used != 1 || inv.Limit != 5 || inv.Level != team.String() {
		t.Fatalf("shared endpoint usage not attributed to team: %+v", status.Dimensions)
	}
	tools := status.Dimensions[quota.DimToolCalls]
	if tools.Used != 1 || tools.Limit != 5 || tools.Level != team.String() {
		t.Fatalf("shared MCP usage not attributed to team: %+v", status.Dimensions)
	}
	usage, err := qs.ListUsage(ctx, quota.UsageQuery{Dimension: quota.DimToolCalls, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Events) != 1 {
		t.Fatalf("shared MCP usage events = %+v, want 1", usage.Events)
	}
	toolEvent := usage.Events[0]
	wantWorker := quota.Subject{Kind: quota.KindWorker, Name: "w2"}
	if toolEvent.Subject != wantWorker || toolEvent.Team != team.Name ||
		toolEvent.Dimension != quota.DimToolCalls || toolEvent.Quantity != 1 ||
		toolEvent.Source != "control-plane" || toolEvent.Ref != "mcp:docs:w2" || toolEvent.Actor != "lin" {
		t.Fatalf("shared MCP usage event = %+v", toolEvent)
	}
}
