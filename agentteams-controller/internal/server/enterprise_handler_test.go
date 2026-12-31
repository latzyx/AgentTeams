package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnterpriseRoutesWired(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
		MockMode:      true,
		WeComEnabled:  true,
		WeComMock:     true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
		Targets: map[string]enterprise.TargetConfig{
			"mock-image": {Kind: "managed"},
		},
	}
	svc := enterprise.NewService(cfg, enterprise.NewMemoryStore(), k8s, "default", "")
	svc.OSS = store
	auth := authpkg.NewCompositeAuthenticator(svc, promptFixtureTokens{
		"admin-token":   {Role: authpkg.RoleAdmin, Username: "admin"},
		"manager-token": {Role: authpkg.RoleManager, Username: "manager"},
		"human-token":   {Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2},
	})
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux

	// Public feature probe.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/options", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"wecom":true`) {
		t.Fatalf("options: %d %s", rec.Code, rec.Body.String())
	}

	// Scoped read routes filter by caller level; writes stay admin-only.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/resources", nil)
	req.Header.Set("Authorization", "Bearer human-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resource list for scoped human: %d %s", rec.Code, rec.Body.String())
	}
	var scopedRes enterprise.Resources
	if err := json.Unmarshal(rec.Body.Bytes(), &scopedRes); err != nil || len(scopedRes.DeployTargets) != 0 || len(scopedRes.MCPServers) != 0 {
		t.Fatalf("scoped resources leaked inventory: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/organization/preview", bytes.NewBufferString(`{"rules":null}`))
	req.Header.Set("Authorization", "Bearer human-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("scoped human reached organization preview: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/resources", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resource list for admin: %d %s", rec.Code, rec.Body.String())
	}
	var res enterprise.Resources
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Targets["mock-image"] != "managed" || !res.WeCom {
		t.Fatalf("resources payload: %s", rec.Body.String())
	}

	// Preview + sync through the HTTP API, then invoke a published endpoint
	// with an issued key through the authenticated chat route.
	body := `{"rules":[{"departmentId":1,"permissionLevel":1}]}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/organization/preview", bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer admin-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	var plan enterprise.Plan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || plan.Revision == "" {
		t.Fatalf("plan: %s", rec.Body.String())
	}
	syncBody, _ := json.Marshal(map[string]any{"revision": plan.Revision, "rules": []enterprise.Rule{{DepartmentID: 1, PermissionLevel: 1}}})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/organization/sync", bytes.NewReader(syncBody))
	req.Header.Set("Authorization", "Bearer admin-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body.String())
	}

	staged, err := svc.MutateEndpoint(ctx, "support", enterprise.EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
	if err != nil {
		t.Fatal(err)
	}
	published, err := svc.MutateEndpoint(ctx, "support", enterprise.EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := svc.MutateEndpoint(ctx, "support", enterprise.EndpointRequest{Action: "key-create", Revision: published["revision"].(string), Label: "app", ExpiresInDays: 7})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/enterprise/endpoints/support/v1/chat/completions", bytes.NewBufferString(`{"model":"support","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+key["apiKey"].(string))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "choices") || !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("chat completion: %d %s", rec.Code, rec.Body.String())
	}
	// The same key must not satisfy admin-only routes.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/organization", nil)
	req.Header.Set("Authorization", "Bearer "+key["apiKey"].(string))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("endpoint key reached admin route: %d %s", rec.Code, rec.Body.String())
	}
}

// TestEnterpriseMatrixProxyRejectsRemovedHuman verifies the mounted
// /api/v1/enterprise/matrix/* route (not wrapped in mw.Authenticate) still
// re-checks the session's Human CR on every request.
func TestEnterpriseMatrixProxyRejectsRemovedHuman(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
		MockMode:      true,
		WeComEnabled:  true,
		WeComMock:     true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
	}
	svc := enterprise.NewService(cfg, enterprise.NewMemoryStore(), k8s, "default", "")
	auth := authpkg.NewCompositeAuthenticator(svc)
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux

	rules := []enterprise.Rule{{DepartmentID: 1, PermissionLevel: 1}}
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
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := callProxy(); rec.Code != http.StatusOK {
		t.Fatalf("valid session via matrix route: %d %s", rec.Code, rec.Body.String())
	}
	var human v1beta1.Human
	if err := k8s.Get(ctx, client.ObjectKey{Name: "wecom-wecom-admin-4d98f6", Namespace: "default"}, &human); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(ctx, &human); err != nil {
		t.Fatal(err)
	}
	if rec := callProxy(); rec.Code != http.StatusUnauthorized {
		t.Fatalf("removed Human reached matrix route: %d %s", rec.Code, rec.Body.String())
	}
}

// TestEndpointKeyRestrictedToOwningChatRoute verifies H7: an atk_ invocation
// key authenticates only the chat-completions route of its owning endpoint.
func TestEndpointKeyRestrictedToOwningChatRoute(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
		MockMode:      true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
		Targets: map[string]enterprise.TargetConfig{
			"mock-image": {Kind: "managed"},
		},
	}
	svc := enterprise.NewService(cfg, enterprise.NewMemoryStore(), k8s, "default", "")
	svc.OSS = store
	auth := authpkg.NewCompositeAuthenticator(svc)
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux

	publish := func(name string) string {
		staged, err := svc.MutateEndpoint(ctx, name, enterprise.EndpointRequest{Action: "stage", Version: "v1", Target: "mock-image"})
		if err != nil {
			t.Fatal(err)
		}
		published, err := svc.MutateEndpoint(ctx, name, enterprise.EndpointRequest{Action: "publish", Revision: staged["revision"].(string), Version: "v1"})
		if err != nil {
			t.Fatal(err)
		}
		key, err := svc.MutateEndpoint(ctx, name, enterprise.EndpointRequest{Action: "key-create", Revision: published["revision"].(string), Label: "app", ExpiresInDays: 7})
		if err != nil {
			t.Fatal(err)
		}
		return key["apiKey"].(string)
	}
	keyA := publish("alpha")
	publish("beta")

	do := func(method, path, token, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		mux.ServeHTTP(rec, r)
		return rec
	}
	// Own chat route succeeds.
	rec := do(http.MethodPost, "/api/v1/enterprise/endpoints/alpha/v1/chat/completions", keyA, `{"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("own chat route: %d %s", rec.Code, rec.Body.String())
	}
	// Other routes reject the endpoint key.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/enterprise/me", ""},
		{http.MethodPost, "/api/v1/enterprise/session/token", ""},
		{http.MethodPost, "/api/v1/enterprise/logout", ""},
		{http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", ""},
		{http.MethodGet, "/api/v1/enterprise/endpoints", ""},
		{http.MethodGet, "/api/v1/enterprise/sessions", ""},
		{http.MethodGet, "/api/v1/enterprise/resources", ""},
		{http.MethodPost, "/api/v1/enterprise/endpoints/beta/v1/chat/completions", `{"messages":[]}`},
		{http.MethodGet, "/api/v1/me", ""},
		{http.MethodGet, "/api/v1/version", ""},
		{http.MethodGet, "/api/v1/files/policy", ""},
	} {
		rec := do(tc.method, tc.path, keyA, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with endpoint key: got %d %s, want 403", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

// TestEnterpriseMatrixRouteUsesUnifiedAuth verifies M1: the matrix proxy is
// wrapped in mw.Authenticate and restricts forwarded paths.
func TestEnterpriseMatrixRouteUsesUnifiedAuth(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
		MockMode:      true,
		WeComEnabled:  true,
		WeComMock:     true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
	}
	svc := enterprise.NewService(cfg, enterprise.NewMemoryStore(), k8s, "default", "")
	auth := authpkg.NewCompositeAuthenticator(svc)
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/matrix/_matrix/client/v3/sync", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("matrix route without auth: %d %s", rec.Code, rec.Body.String())
	}

	rules := []enterprise.Rule{{DepartmentID: 1, PermissionLevel: 1}}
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
	call := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("/api/v1/enterprise/matrix/_matrix/client/v3/sync"); rec.Code != http.StatusOK {
		t.Fatalf("authenticated matrix sync: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("/api/v1/enterprise/matrix/_synapse/admin/v1/users"); rec.Code != http.StatusNotFound {
		t.Fatalf("non-whitelisted matrix path: %d %s", rec.Code, rec.Body.String())
	}
}
