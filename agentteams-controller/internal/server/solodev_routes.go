package server

import (
	"context"
	"log"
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
	// Pluggable execution layer (docs/design/solo-dev-team.zh-CN.md §12),
	// now maintained from the dashboard backend (§15): stored
	// configuration wins over the environment, the environment wins over
	// built-in defaults. Nothing stored keeps the historical env-only
	// behavior byte for byte. An infeasible selection degrades loudly to
	// the embedded workspace — never a silent misconfiguration.
	var cfgStore solodev.ConfigStore = nil
	if deps.OSS != nil {
		cfgStore = solodev.NewOSSConfigStore(deps.OSS)
	} else {
		cfgStore = solodev.NewMemoryConfigStore()
	}
	env := solodev.EnvDefaultsFromOS()
	var stored solodev.RuntimeConfig
	if cfg, err := cfgStore.LoadConfig(context.Background()); err != nil {
		log.Printf("[solo-dev] runtime configuration unreadable, following environment only: %v", err)
	} else {
		stored = cfg
	}
	eff := solodev.ResolveEffective(stored, env)
	for _, warn := range eff.Warnings {
		log.Printf("[solo-dev] %s", warn)
	}
	execLayer, execErr := solodev.BuildLayer(eff)
	if execErr != nil {
		log.Printf("[solo-dev] execution layer disabled, falling back to embedded: %v", execErr)
	}
	svc := solodev.NewService(store, solodev.DefaultTeam, audit.NewClient(deps.OSS))
	svc.Exec = execLayer
	// Skill-refinement auto-proposer (design doc §13): Core ships none —
	// an unset or unregistered adapter keeps proposals manual through the
	// refine API.
	if eff.RefineAdapter != "" {
		if refiner := solodev.RefineProposerByName(eff.RefineAdapter); refiner != nil {
			svc.Refiner = refiner
		} else {
			log.Printf("[solo-dev] refine proposer %q not registered; proposals stay manual", eff.RefineAdapter)
		}
	}
	if deps.Client != nil {
		svc.TeamExists = func(ctx context.Context, name string) bool {
			var team v1beta1.Team
			return deps.Client.Get(ctx, client.ObjectKey{Namespace: deps.Namespace, Name: name}, &team) == nil
		}
	}
	h := solodev.NewHandler(svc)
	h.Config = cfgStore
	h.Env = env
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
	// Repository binding of the default project (execution layer §12).
	mux.Handle("POST /api/v1/enterprise/solo-dev/binding", route(h.BindProject))
	mux.Handle("GET /api/v1/enterprise/solo-dev/binding", route(h.Binding))
	// Skill refinement (§13): experiment lifecycle over the requirement
	// pool. Reads need login; start/proposal/probe/review are admin-only.
	mux.Handle("POST /api/v1/enterprise/solo-dev/refine", route(h.RefineStart))
	mux.Handle("GET /api/v1/enterprise/solo-dev/refine", route(h.RefineList))
	mux.Handle("GET /api/v1/enterprise/solo-dev/refine/{id}", route(h.RefineGet))
	mux.Handle("POST /api/v1/enterprise/solo-dev/refine/{id}/proposal", route(h.RefineProposal))
	mux.Handle("POST /api/v1/enterprise/solo-dev/refine/{id}/probe", route(h.RefineProbe))
	mux.Handle("POST /api/v1/enterprise/solo-dev/refine/{id}/review", route(h.RefineReview))
	// Runtime configuration maintenance (§15): dashboard-editable execution
	// layer / harness / refine settings, stored > env > default. Admin-only
	// — the payload carries deployment shape, and PUT hot-applies the layer.
	mux.Handle("GET /api/v1/enterprise/solo-dev/config", route(h.ConfigGet))
	mux.Handle("PUT /api/v1/enterprise/solo-dev/config", route(h.ConfigPut))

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
	g("POST", "/binding", h.BindProject)
	g("GET", "/binding", h.Binding)
	g("POST", "/refine", h.RefineStart)
	g("GET", "/refine", h.RefineList)
	g("GET", "/refine/{id}", h.RefineGet)
	g("POST", "/refine/{id}/proposal", h.RefineProposal)
	g("POST", "/refine/{id}/probe", h.RefineProbe)
	g("POST", "/refine/{id}/review", h.RefineReview)
}
