package server

// Pins the §15 dashboard-maintainable runtime configuration contract end to
// end through the real mux and auth chain: admin-only GET/PUT, stored > env
// > default provenance, loud validation errors and a hot-applied execution
// layer — no controller restart needed.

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

func TestSoloDevConfigRoutes(t *testing.T) {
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
		reader := bytes.NewBufferString(body)
		req := httptest.NewRequest(method, path, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Reads and writes are admin-only.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/config", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth config get: %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/config", "", "human-token"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin config get: %d", rec.Code)
	}
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config", `{"execLayer":"embedded"}`, "human-token"); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin config put: %d", rec.Code)
	}

	// Defaults: nothing stored, effective embedded/builtin, provenance
	// "default", no warnings, registries listed.
	type view struct {
		Config    map[string]any `json:"config"`
		Effective struct {
			ExecLayer   string            `json:"execLayer"`
			ExecRuntime string            `json:"execRuntime"`
			Sources     map[string]string `json:"sources"`
			Warnings    []string          `json:"warnings"`
		} `json:"effective"`
		Registered map[string][]string `json:"registered"`
	}
	var v view
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/config", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("config get: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Effective.ExecLayer != "embedded" || v.Effective.ExecRuntime != "builtin" {
		t.Fatalf("default effective: %+v", v.Effective)
	}
	if v.Effective.Sources["execLayer"] != "default" {
		t.Fatalf("default provenance: %+v", v.Effective.Sources)
	}
	if len(v.Effective.Warnings) != 0 {
		t.Fatalf("default view must be warning-free: %v", v.Effective.Warnings)
	}
	if _, ok := v.Registered["execAdapters"]; !ok {
		t.Fatalf("registered adapters missing: %+v", v.Registered)
	}

	// Validation is loud: unknown values and infeasible selections are 400.
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config", `{"execLayer":"k8s"}`, "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown execLayer: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config", `{"execLayer":"git-sandbox"}`, "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("git-sandbox without root: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config", `{"execRuntime":"sdk"}`, "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown execRuntime: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config", `{"unknown":true}`, "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown body field: %d %s", rec.Code, rec.Body.String())
	}

	// Before the switch the execution layer is off: binding says so.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/binding", `{"repo":{"kind":"remote","url":"https://git.local/a/b"}}`, "admin-token"); !strings.Contains(rec.Body.String(), "执行层未启用") {
		t.Fatalf("binding error before enable: %d %s", rec.Code, rec.Body.String())
	}

	// Save git-sandbox with a root: 200, stored provenance, updated stamp.
	if rec := do(http.MethodPut, "/api/v1/enterprise/solo-dev/config",
		`{"execLayer":"git-sandbox","execRoot":"C:/solodev-rt","execRuntime":"builtin"}`,
		"admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("config put: %d %s", rec.Code, rec.Body.String())
	}
	v = view{}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/config", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("config get after put: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Effective.ExecLayer != "git-sandbox" || v.Effective.Sources["execLayer"] != "stored" {
		t.Fatalf("stored provenance: %+v", v.Effective)
	}
	if v.Config["execRoot"] != "C:/solodev-rt" || v.Config["updatedBy"] != "admin" {
		t.Fatalf("stored config: %+v", v.Config)
	}

	// Hot-apply: the binding endpoint now gets past the layer gate (the
	// request fails on the unreachable repo, not on a disabled layer).
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/binding", `{"repo":{"kind":"remote","url":"https://git.local/a/b"}}`, "admin-token"); strings.Contains(rec.Body.String(), "执行层未启用") {
		t.Fatalf("layer was not hot-applied: %d %s", rec.Code, rec.Body.String())
	}
}
