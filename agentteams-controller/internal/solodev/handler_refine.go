package solodev

// HTTP handlers for skill-refinement experiments (design doc §13). Reads
// need login; every state-changing action is admin-only — starting an
// experiment, submitting a proposal, running the probe pair and reviewing
// the evidence are all human decisions on shared skill content
// (guardrail 2).

import (
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// RefineStart opens a refinement experiment over a finished requirement.
func (h *Handler) RefineStart(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in RefineStartInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.StartRefine(r.Context(), in, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, out)
}

// RefineList lists the scoped project's refinement experiments.
func (h *Handler) RefineList(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.RefineExperiments(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"experiments": out})
}

// RefineGet returns one experiment by ID.
func (h *Handler) RefineGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.RefineExperimentOf(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// RefineProposal attaches a manual candidate skill edit to a proposed
// experiment (the manual path of the pluggable proposer slot).
func (h *Handler) RefineProposal(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in RefineEdit
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	// An empty skillName defaults to the experiment's target skill (the
	// service applies the default; the admin proposes a lesson for the
	// skill under refinement).
	out, err := svc.SubmitRefineProposal(r.Context(), r.PathValue("id"), in, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// RefineProbe runs the contrastive probe pair through the closed loop and
// records the evidence (no automatic adoption).
func (h *Handler) RefineProbe(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.RunRefineProbe(r.Context(), r.PathValue("id"), actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

// RefineReview is the admin decision on an awaiting_review experiment.
func (h *Handler) RefineReview(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in RefineReviewInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.ReviewRefine(r.Context(), r.PathValue("id"), in, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}
