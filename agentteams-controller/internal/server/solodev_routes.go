package server

import (
	"context"
	"net/http"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// registerSoloDevRoutes mounts the one-person development team closed loop
// under the enterprise API surface, reusing its authentication chain.
func registerSoloDevRoutes(
	mux *http.ServeMux,
	enterpriseRoute func(bool, http.Handler) http.Handler,
	deps ServerDeps,
) {
	var store solodev.Store = solodev.NewMemoryStore()
	if deps.OSS != nil {
		store = &solodev.OSSStore{OSS: deps.OSS}
	}
	svc := solodev.NewService(store, solodev.DefaultTeam, audit.NewClient(deps.OSS))
	if deps.Client != nil {
		svc.TeamExists = func(ctx context.Context, name string) bool {
			var team v1beta1.Team
			return deps.Client.Get(ctx, client.ObjectKey{Namespace: deps.Namespace, Name: name}, &team) == nil
		}
	}
	h := solodev.NewHandler(svc)
	route := func(next http.HandlerFunc) http.Handler {
		return enterpriseRoute(false, next)
	}
	// Legacy single-project routes: no project parameter maps to the
	// default project (enterprise/solo-dev.json). They stay fully
	// compatible for existing dashboard and IM callers.
	mux.Handle("GET /api/v1/enterprise/solo-dev/projects", route(h.Projects))
	mux.Handle("GET /api/v1/enterprise/solo-dev/overview", route(h.Overview))
	mux.Handle("GET /api/v1/enterprise/solo-dev/requirements", route(h.Requirements))
	mux.Handle("POST /api/v1/enterprise/solo-dev/requirements", route(h.CreateRequirement))
	mux.Handle("POST /api/v1/enterprise/solo-dev/intake", route(h.Intake))
	mux.Handle("GET /api/v1/enterprise/solo-dev/requirements/{id}", route(h.Requirement))
	mux.Handle("POST /api/v1/enterprise/solo-dev/requirements/{id}/step", route(h.Step))
	mux.Handle("POST /api/v1/enterprise/solo-dev/requirements/{id}/run", route(h.Run))
	mux.Handle("POST /api/v1/enterprise/solo-dev/requirements/{id}/feedback", route(h.Feedback))
	mux.Handle("GET /api/v1/enterprise/solo-dev/skills", route(h.Skills))
	mux.Handle("GET /api/v1/enterprise/solo-dev/learning", route(h.Learning))
	mux.Handle("GET /api/v1/enterprise/solo-dev/workspace", route(h.Workspace))
	mux.Handle("POST /api/v1/enterprise/solo-dev/demo", route(h.Demo))

	// Per-project routes: same surface scoped to {project} (each project
	// keeps its own state document, requirement pool and skill layer).
	// Every route also accepts ?project=<name> on the legacy paths.
	g := func(method, pattern string, next http.HandlerFunc) {
		mux.Handle(method+" /api/v1/enterprise/solo-dev/projects/{project}"+pattern, route(next))
	}
	g("GET", "/overview", h.Overview)
	g("GET", "/requirements", h.Requirements)
	g("POST", "/requirements", h.CreateRequirement)
	g("POST", "/intake", h.Intake)
	g("GET", "/requirements/{id}", h.Requirement)
	g("POST", "/requirements/{id}/step", h.Step)
	g("POST", "/requirements/{id}/run", h.Run)
	g("POST", "/requirements/{id}/feedback", h.Feedback)
	g("GET", "/skills", h.Skills)
	g("GET", "/learning", h.Learning)
	g("GET", "/workspace", h.Workspace)
	g("POST", "/demo", h.Demo)
}
