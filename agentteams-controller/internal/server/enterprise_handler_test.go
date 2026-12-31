package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnterpriseRoutesWired(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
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

	// Admin-only routes enforce RBAC at the controller.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/enterprise/resources", nil)
	req.Header.Set("Authorization", "Bearer human-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("resource list for non-admin: %d %s", rec.Code, rec.Body.String())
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
