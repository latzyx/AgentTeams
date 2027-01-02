package solodev

import (
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// Dashboard-maintainable runtime configuration (后端配置可维护): the
// configuration view and update endpoints. GET and PUT are admin-only — the
// payload contains deployment shape (filesystem roots) that operator-level
// eyes should gate, and updates hot-swap the running execution layer.

// configView is the shared GET/PUT response shape.
type configView struct {
	Config     *RuntimeConfig    `json:"config"`
	Effective  EffectiveConfig   `json:"effective"`
	Registered map[string]any    `json:"registered"`
	EnvNames   map[string]string `json:"envNames"`
}

func (h *Handler) buildConfigView(stored RuntimeConfig) configView {
	return configView{
		Config:    &stored,
		Effective: ResolveEffective(stored, h.Env),
		Registered: map[string]any{
			"execAdapters":    exec.RegisteredAdapters(),
			"refineProposers": RegisteredRefineProposers(),
		},
		EnvNames: EnvVarNames(),
	}
}

// ConfigGet returns the stored configuration (all fields empty when nothing
// has been maintained from the backend yet), the effective resolution with
// per-field provenance (stored / env / default) and the registered adapter
// names.
func (h *Handler) ConfigGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, true); !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	stored, err := storedOf(r.Context(), h.Config)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, h.buildConfigView(stored))
}

// ConfigPut saves the configuration and hot-applies it: the execution layer
// and refine proposer of the running service are rebuilt immediately, so
// changes take effect for subsequent requests without a controller restart.
// Guardrail semantics: invalid values are rejected with 400, infeasible but
// storable combinations degrade loudly (warnings in the response), and
// concurrent saves surface 409.
func (h *Handler) ConfigPut(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	if h.Config == nil {
		httputil.WriteError(w, http.StatusInternalServerError, "配置存储不可用")
		return
	}
	var in RuntimeConfigInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	if err := ValidateRuntimeConfigInput(in, h.Env); err != nil {
		writeErr(w, err)
		return
	}
	stored := RuntimeConfig{
		ExecLayer:     strings.TrimSpace(in.ExecLayer),
		ExecRoot:      strings.TrimSpace(in.ExecRoot),
		ExecRuntime:   strings.TrimSpace(in.ExecRuntime),
		ExecAdapter:   strings.TrimSpace(in.ExecAdapter),
		RefineAdapter: strings.TrimSpace(in.RefineAdapter),
		UpdatedAt:     time.Now().UTC(),
		UpdatedBy:     actorOf(caller),
	}
	if err := h.Config.SaveConfig(r.Context(), stored); err != nil {
		writeErr(w, err)
		return
	}
	eff := ResolveEffective(stored, h.Env)
	if err := h.Service.ApplyRuntime(eff); err != nil {
		writeErr(w, err)
		return
	}
	h.Service.recordAudit(r.Context(), actorOf(caller), "config-update", ConfigKey,
		"execLayer="+eff.ExecLayer+" execRuntime="+eff.ExecRuntime+
			" execAdapter="+eff.ExecAdapter+" refineAdapter="+eff.RefineAdapter)
	writeJSON(w, 200, h.buildConfigView(stored))
}
