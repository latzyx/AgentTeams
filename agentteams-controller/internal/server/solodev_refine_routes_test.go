package server

// Pins the §13 skill-refinement API end to end through the real mux and
// auth chain: the admin-only gate, the full experiment lifecycle
// (start → proposal → probe → review) on the embedded workspace, the 404
// contract and per-project scoping.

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

func TestSoloDevRefineRoutes(t *testing.T) {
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

	// Create and complete a base requirement on the default project.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/requirements", `{"title":"精炼基线：表单必填校验","body":"校验必填字段","source":"dashboard"}`, "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("base create: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Requirements []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"requirements"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/requirements", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("list: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	baseID := list.Requirements[0].ID
	var baseReq struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/requirements/"+baseID+"/run", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("base run: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &baseReq); err != nil || baseReq.Status != "done" {
		t.Fatalf("base run body: %s (%v)", rec.Body.String(), err)
	}

	// Auth gates: reads need login, state changes need admin.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/refine", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth refine list: %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine", `{"requirementId":"`+baseID+`"}`, "human-token"); rec.Code != http.StatusForbidden {
		t.Fatalf("human refine start: %d %s", rec.Code, rec.Body.String())
	}

	// Start the experiment.
	var exp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Skill  string `json:"skillName"`
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine", `{"requirementId":"`+baseID+`"}`, "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("refine start: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &exp); err != nil || exp.Status != "proposed" {
		t.Fatalf("refine start body: %s (%v)", rec.Body.String(), err)
	}

	// Unknown experiments 404 on every transition.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/refine/refine-none", "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown experiment: %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine/refine-none/probe", "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown experiment probe: %d", rec.Code)
	}

	// Proposal: empty skillName defaults to the experiment target skill.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine/"+exp.ID+"/proposal", `{"lesson":"表单校验先梳理字段清单再实现"}`, "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("proposal: %d %s", rec.Code, rec.Body.String())
	}

	// Probe pair through the closed loop; evidence parks on review.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine/"+exp.ID+"/probe", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("probe: %d %s", rec.Code, rec.Body.String())
	} else {
		var probed struct {
			Status   string `json:"status"`
			Evidence *struct {
				Verdict string `json:"verdict"`
			} `json:"evidence"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &probed); err != nil || probed.Status != "awaiting_review" || probed.Evidence == nil {
			t.Fatalf("probe body: %s (%v)", rec.Body.String(), err)
		}
	}

	// Review approval applies the edit; the skill carries the lesson.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/refine/"+exp.ID+"/review", `{"approve":true,"comment":"采纳"}`, "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("review: %d %s", rec.Code, rec.Body.String())
	} else {
		var reviewed struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reviewed); err != nil || reviewed.Status != "adopted" {
			t.Fatalf("review body: %s (%v)", rec.Body.String(), err)
		}
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/skills", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("skills: %d", rec.Code)
	} else {
		var skills struct {
			Skills []struct {
				Name    string   `json:"name"`
				Version int      `json:"version"`
				Lessons []string `json:"lessons"`
			} `json:"skills"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &skills); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, sk := range skills.Skills {
			if sk.Name == exp.Skill {
				for _, l := range sk.Lessons {
					if strings.Contains(l, "字段清单") {
						found = true
					}
				}
			}
		}
		if !found {
			t.Fatalf("adopted lesson missing from skills: %s", rec.Body.String())
		}
	}

	// The listing keeps experiment history with the terminal status.
	var listOut struct {
		Experiments []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"experiments"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/refine", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("refine list: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &listOut); err != nil || len(listOut.Experiments) != 1 || listOut.Experiments[0].Status != "adopted" {
		t.Fatalf("refine list body: %s (%v)", rec.Body.String(), err)
	}

	// A second project refines its own pool in isolation.
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/projects/web/requirements", `{"title":"web 项目精炼基线：状态徽章","body":"状态展示","source":"dashboard"}`, "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("web create: %d %s", rec.Code, rec.Body.String())
	}
	var webList struct {
		Requirements []struct{ ID string } `json:"requirements"`
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/web/requirements", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("web list: %d", rec.Code)
	} else if err := json.Unmarshal(rec.Body.Bytes(), &webList); err != nil {
		t.Fatal(err)
	}
	webID := webList.Requirements[0].ID
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/projects/web/requirements/"+webID+"/run", "", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("web run: %d %s", rec.Code, rec.Body.String())
	}
	var webExp struct {
		ID string `json:"id"`
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/solo-dev/projects/web/refine", `{"requirementId":"`+webID+`"}`, "admin-token"); rec.Code != http.StatusCreated {
		t.Fatalf("web refine start: %d %s", rec.Code, rec.Body.String())
	} else if err := json.Unmarshal(rec.Body.Bytes(), &webExp); err != nil {
		t.Fatal(err)
	}
	// Experiments stay scoped per project document.
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/refine/"+webExp.ID, "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project experiment read: %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/api/v1/enterprise/solo-dev/projects/web/refine/"+exp.ID, "", "admin-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-project default experiment read: %d", rec.Code)
	}
}
