package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestEnterpriseAgentShareRoutes covers the team-sharing HTTP contract:
// admin-only mutations, scoped read filtering, revision conflicts and audit.
func TestEnterpriseAgentShareRoutes(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(
		&v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "sales", Namespace: "default"}},
		&v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"}},
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"}},
	).Build()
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
	svc.Audit = audit.NewClient(store)
	auth := authpkg.NewCompositeAuthenticator(svc, promptFixtureTokens{
		"admin-token": {Role: authpkg.RoleAdmin, Username: "admin"},
		"human-token": {Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2, Teams: []string{"sales"}},
	})
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw, Enterprise: svc}).Mux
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

	// Scoped callers cannot mutate shares.
	rec := do(http.MethodPost, "/api/v1/enterprise/agent-shares", "human-token", `{"agentKind":"worker","agentName":"w1","team":"sales","permission":"read"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human created share: %d %s", rec.Code, rec.Body.String())
	}
	// Admin creates the share.
	rec = do(http.MethodPost, "/api/v1/enterprise/agent-shares", "admin-token", `{"agentKind":"worker","agentName":"w1","team":"sales","permission":"read"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	var created enterprise.AgentShare
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Revision == "" || created.Permission != "read" {
		t.Fatalf("created share payload: %s err=%v", rec.Body.String(), err)
	}
	// Duplicate create conflicts.
	rec = do(http.MethodPost, "/api/v1/enterprise/agent-shares", "admin-token", `{"agentKind":"worker","agentName":"w1","team":"sales","permission":"read"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate share: %d %s", rec.Code, rec.Body.String())
	}
	// Scoped reads see only their team.
	rec = do(http.MethodGet, "/api/v1/enterprise/agent-shares", "human-token", "")
	var listed []enterprise.AgentShare
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listed) != nil || len(listed) != 1 || listed[0].Team != "sales" {
		t.Fatalf("human shares list: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/agent-shares/worker/w1", "human-token", "")
	var agentShares []enterprise.AgentShare
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &agentShares) != nil || len(agentShares) != 1 {
		t.Fatalf("agent shares query: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/teams/sales/agents", "human-token", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("team shared agents: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/teams/other/agents", "human-token", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign team shared agents: %d %s", rec.Code, rec.Body.String())
	}
	// The shared worker appears in the member's resource catalog.
	rec = do(http.MethodGet, "/api/v1/enterprise/resources", "human-token", "")
	var resources enterprise.Resources
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resources) != nil {
		t.Fatalf("shared resources: %d %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, w := range resources.Workers {
		if w.Name == "w1" && w.Shared && w.Permission == "read" {
			found = true
		}
	}
	if !found || len(resources.SharedAgents) != 1 || resources.SharedAgents[0].AgentName != "w1" {
		t.Fatalf("shared worker resources: %s", rec.Body.String())
	}

	// Scoped callers cannot update or delete.
	rec = do(http.MethodPut, "/api/v1/enterprise/agent-shares/worker/w1/sales", "human-token", `{"permission":"use","revision":"`+created.Revision+`"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human updated share: %d %s", rec.Code, rec.Body.String())
	}
	// Revision conflicts and successful update.
	rec = do(http.MethodPut, "/api/v1/enterprise/agent-shares/worker/w1/sales", "admin-token", `{"permission":"use","revision":"stale"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale update: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPut, "/api/v1/enterprise/agent-shares/worker/w1/sales", "admin-token", `{"permission":"use","revision":"`+created.Revision+`"}`)
	var updated enterprise.AgentShare
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &updated) != nil || updated.Permission != "use" || updated.Revision == created.Revision {
		t.Fatalf("update share: %d %s", rec.Code, rec.Body.String())
	}
	// Delete requires revision; stale conflicts; current succeeds.
	rec = do(http.MethodDelete, "/api/v1/enterprise/agent-shares/worker/w1/sales", "admin-token", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete without revision: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodDelete, "/api/v1/enterprise/agent-shares/worker/w1/sales?revision=stale", "admin-token", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete stale revision: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodDelete, "/api/v1/enterprise/agent-shares/worker/w1/sales?revision="+updated.Revision, "admin-token", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete share: %d %s", rec.Code, rec.Body.String())
	}

	// Every mutation was audited.
	key := "audit/" + time.Now().UTC().Format("2006-01-02") + ".jsonl"
	raw, err := store.GetObject(ctx, key)
	if err != nil {
		t.Fatalf("audit object missing: %v", err)
	}
	for _, action := range []string{"enterprise_agent_share_create", "enterprise_agent_share_update", "enterprise_agent_share_delete"} {
		if !strings.Contains(string(raw), action) {
			t.Fatalf("audit missing %s: %s", action, raw)
		}
	}
}
