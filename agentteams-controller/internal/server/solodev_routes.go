package server

import (
	"context"
	"log"
	"net/http"
	"os"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev"
	solodevexec "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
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
	// Pluggable execution layer (docs/design/solo-dev-team.zh-CN.md §12):
	// AGENTTEAMS_SOLODEV_EXEC=git-sandbox enables per-project repositories
	// with branch + worktree execution and merge-back delivery. Unset /
	// "embedded" / "off" (or a misconfigured value) keep the embedded
	// in-document workspace — the loop's original behavior.
	execLayer, execErr := solodevexec.FromEnv(os.Getenv(solodevexec.EnvName), os.Getenv(solodevexec.EnvRoot))
	if execErr != nil {
		log.Printf("[solo-dev] execution layer disabled, falling back to embedded: %v", execErr)
	}
	// Harness adapter slot (§12.5): AGENTTEAMS_SOLODEV_EXEC_RUNTIME=harness
	// hands development to a registered HarnessAdapter (from its own
	// Harness repo) while the git layer keeps owning branches and
	// merge-back. Core ships no adapter — an unregistered or unset adapter
	// degrades to the built-in deterministic executor.
	if execLayer != nil {
		if gs, ok := execLayer.(*solodevexec.GitSandbox); ok {
			switch os.Getenv(solodevexec.EnvRuntime) {
			case solodevexec.RuntimeHarness:
				name := os.Getenv(solodevexec.EnvAdapter)
				if name == "" {
					log.Printf("[solo-dev] harness runtime requested but %s is empty; staying with builtin executor", solodevexec.EnvAdapter)
					break
				}
				if adapter := solodevexec.Adapter(name); adapter != nil {
					gs.SetHarness(adapter, true)
				} else {
					log.Printf("[solo-dev] harness adapter %q not registered; staying with builtin executor", name)
				}
			case "", solodevexec.RuntimeBuiltin:
				// Built-in deterministic executor (default).
			default:
				log.Printf("[solo-dev] unknown %s value %q; staying with builtin executor", solodevexec.EnvRuntime, os.Getenv(solodevexec.EnvRuntime))
			}
		}
	}
	svc := solodev.NewService(store, solodev.DefaultTeam, audit.NewClient(deps.OSS))
	svc.Exec = execLayer
	// Skill-refinement auto-proposer (design doc §13): Core ships none —
	// an unset or unregistered AGENTTEAMS_SOLODEV_REFINE_ADAPTER keeps
	// proposals manual through the refine API.
	if name := os.Getenv(solodev.EnvRefineAdapter); name != "" {
		if refiner := solodev.RefineProposerByName(name); refiner != nil {
			svc.Refiner = refiner
		} else {
			log.Printf("[solo-dev] refine proposer %q not registered; proposals stay manual", name)
		}
	}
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
