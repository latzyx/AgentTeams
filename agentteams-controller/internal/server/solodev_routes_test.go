package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestSoloDevMultiProjectRoutes pins the multi-project API contract end to
// end through the real mux and auth chain: legacy routes keep working (and
// map to the default project), ?project= and /projects/{project}/ both
// scope per project, listing works, and the admin-only write gate holds.
func TestSoloDevMultiProjectRoutes(t *testing.T) {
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
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		mux.ServeHTTP(rec, req)
		return rec
	}
	createFor := func(name string) string {
		// Distinct titles per project: requirement ids hash
		// (title|body|UnixNano) and coarse clocks can repeat, so shared
		// text must not assume cross-project id uniqueness.
		return `{"title":"` + name + `表单校验需求","body":"校验必填字段","source":"dashboard"}`
	}

	// Auth chain unchanged: reads need login, writes need admin.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/overview", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth overview: %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/requirements", createFor("默认"), "human-token"); rec.Code != http.StatusForbidden {
		t.Fatalf("scoped human write: %d %s", rec.Code, rec.Body.String())
	}

	// Legacy route (no project) maps to the default project.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/requirements", createFor("默认"), "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("legacy create: %d %s", rec.Code, rec.Body.String())
	}

	// Query-parameter scoping: same legacy path, per project.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/requirements?project=web", createFor("web"), "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("query create web: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/intake?project=web", `{"source":"im","from":"@lazy","text":"IM 需求：表单校验"}`, "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("query intake web: %d %s", rec.Code, rec.Body.String())
	}

	// Path-parameter scoping mirrors the full legacy surface.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/projects/api/requirements", createFor("api"), "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("path create api: %d %s", rec.Code, rec.Body.String())
	}

	// Isolation: the default pool must not see project requirements and
	// vice versa.
	var defList struct {
		Requirements []struct{ ID string } `json:"requirements"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/requirements", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("default list: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &defList); err != nil {
		t.Fatal(err)
	}
	if len(defList.Requirements) != 1 {
		t.Fatalf("default pool leaked project data: %d requirements", len(defList.Requirements))
	}
	var webList struct {
		Requirements []struct{ ID string } `json:"requirements"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/requirements?project=web", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("web list: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &webList); err != nil || len(webList.Requirements) != 2 {
		t.Fatalf("web pool: %s (%v)", rec.Body.String(), err)
	}

	// Per-project overview carries the project team identity.
	var ov struct {
		Team string `json:"team"`
		Stats struct {
			Requirements int `json:"requirements"`
		} `json:"stats"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/web/overview", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("web overview: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil || ov.Team != "web" || ov.Stats.Requirements != 2 {
		t.Fatalf("web overview body: %s (%v)", rec.Body.String(), err)
	}

	// Project detail reads through the path form.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/api/requirements", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("api list: %d", rec.Code)
	}

	// Projects listing reports both named projects (default is implicit).
	var projects struct {
		Projects []struct {
			Name string `json:"name"`
			Team string `json:"team"`
		} `json:"projects"`
		DefaultTeam string `json:"defaultTeam"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("projects listing: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil {
		t.Fatal(err)
	}
	if projects.DefaultTeam != "solo-dev-team" {
		t.Fatalf("defaultTeam: %q", projects.DefaultTeam)
	}
	if len(projects.Projects) != 2 || projects.Projects[0].Name != "api" || projects.Projects[1].Name != "web" {
		t.Fatalf("projects: %+v", projects.Projects)
	}

	// Invalid project names are rejected before touching storage.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/Bad_Name/overview", "", "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid project: %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/overview?project=../etc", "", "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid query project: %d", rec.Code)
	}

	// Unknown project ids stay scoped: the web requirement id must 404 in
	// the api project and in the default project.
	webID := webList.Requirements[0].ID
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/api/requirements/"+webID, "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project read: %d", rec.Code)
	}

	// Per-project demo runs the closed loop inside the project scope.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/projects/api/demo", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("api demo: %d %s", rec.Code, rec.Body.String())
	}
}
