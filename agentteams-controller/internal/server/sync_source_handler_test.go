package server

import (
	"bytes"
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

func TestEnterpriseSyncSourceRoutesWired(t *testing.T) {
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	cfg := enterprise.Config{
		Enabled:       true,
		MockMode:      true,
		MatrixDomain:  "test.local",
		DashboardBase: "/dashboard",
	}
	svc := enterprise.NewService(cfg, enterprise.NewMemoryStore(), k8s, "default", "")
	svc.OSS = store
	auth := authpkg.NewCompositeAuthenticator(svc, promptFixtureTokens{
		"admin-token": {Role: authpkg.RoleAdmin, Username: "admin"},
		"human-token": {Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2},
	})
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux

	do := func(method, path, body, token string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var reader *bytes.Buffer
		if body != "" {
			reader = bytes.NewBufferString(body)
		} else {
			reader = bytes.NewBuffer(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		req.Header.Set("Authorization", "Bearer "+token)
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Admin-only: scoped humans are rejected.
	if rec := do(http.MethodGet, "/api/v1/enterprise/sync-sources", "", "human-token"); rec.Code != http.StatusForbidden {
		t.Fatalf("scoped list: %d %s", rec.Code, rec.Body.String())
	}
	createBody := `{"id":"route-src","name":"Route","kind":"im","provider":"mock","credentials":{"token":"secret"}}`
	rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources", createBody, "admin-token")
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var view enterprise.SyncSourceView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != "route-src" {
		t.Fatalf("create body: %s (%v)", rec.Body.String(), err)
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/sync-sources/route-src", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources/route-src/preview", "", "admin-token"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"status":"preview"`) {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources/route-src/sync", "{}", "admin-token"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"status":"succeeded"`) {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/sync-sources/route-src/runs", "", "admin-token"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"sourceId":"route-src"`) {
		t.Fatalf("runs: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/v1/enterprise/sync-sources/route-src", "", "admin-token"); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/sync-sources/route-src", "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing: %d %s", rec.Code, rec.Body.String())
	}
}
