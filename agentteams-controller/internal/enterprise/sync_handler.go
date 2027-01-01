package enterprise

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func callerDisplayName(caller *authpkg.CallerIdentity) string {
	if caller == nil {
		return ""
	}
	if caller.Username != "" {
		return caller.Username
	}
	if caller.MatrixUserID != "" {
		return caller.MatrixUserID
	}
	return caller.Role
}

func decodeOptionalJSON(r *http.Request, dst any, limit int64) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return errorf(http.StatusBadRequest, "读取请求失败")
	}
	if int64(len(raw)) > limit {
		return errorf(http.StatusRequestEntityTooLarge, "请求体过大")
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return errorf(http.StatusBadRequest, "请求格式无效")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errorf(http.StatusBadRequest, "请求格式无效")
	}
	return nil
}

// SyncSources handles GET /api/v1/enterprise/sync-sources.
func (h *Handler) SyncSources(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	list, err := h.svc.ListSyncSources(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// CreateSyncSource handles POST /api/v1/enterprise/sync-sources.
func (h *Handler) CreateSyncSource(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var input SyncSourceInput
	if err := decodeJSON(r, &input, 128<<10); err != nil {
		writeErr(w, err)
		return
	}
	view, err := h.svc.CreateSyncSource(r.Context(), input)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_sync_source_create", view.ID, "kind="+view.Kind+" provider="+view.Provider)
	writeJSON(w, http.StatusCreated, view)
}

// SyncSource handles GET /api/v1/enterprise/sync-sources/{id}.
func (h *Handler) SyncSource(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	view, err := h.svc.GetSyncSource(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// UpdateSyncSource handles PUT /api/v1/enterprise/sync-sources/{id}.
func (h *Handler) UpdateSyncSource(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var input SyncSourceInput
	if err := decodeJSON(r, &input, 128<<10); err != nil {
		writeErr(w, err)
		return
	}
	id := r.PathValue("id")
	view, err := h.svc.UpdateSyncSource(r.Context(), id, input)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_sync_source_update", id, "kind="+view.Kind+" provider="+view.Provider+" enabled="+strconv.FormatBool(view.Enabled))
	writeJSON(w, http.StatusOK, view)
}

// DeleteSyncSource handles DELETE /api/v1/enterprise/sync-sources/{id}.
func (h *Handler) DeleteSyncSource(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := h.svc.DeleteSyncSource(r.Context(), id, r.URL.Query().Get("revision")); err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_sync_source_delete", id, "")
	w.WriteHeader(http.StatusNoContent)
}

// RunSyncSource handles POST /api/v1/enterprise/sync-sources/{id}/sync.
// The body is optional; {"dryRun":true} previews the diff without applying.
func (h *Handler) RunSyncSource(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		DryRun bool `json:"dryRun"`
	}
	if err := decodeOptionalJSON(r, &body, 8<<10); err != nil {
		writeErr(w, err)
		return
	}
	id := r.PathValue("id")
	run, err := h.svc.RunSyncSource(r.Context(), id, SyncTriggerManual, callerDisplayName(caller), body.DryRun)
	if run != nil && !run.DryRun {
		h.svc.RecordAudit(r.Context(), caller, "enterprise_sync_source_sync", id,
			fmt.Sprintf("status=%s trigger=%s members=%d", run.Status, run.Trigger, run.Members))
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// PreviewSyncSource handles POST /api/v1/enterprise/sync-sources/{id}/preview.
// It computes and returns the diff without applying it.
func (h *Handler) PreviewSyncSource(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	run, err := h.svc.RunSyncSource(r.Context(), id, SyncTriggerManual, callerDisplayName(caller), true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// SyncSourceRuns handles GET /api/v1/enterprise/sync-sources/{id}/runs.
func (h *Handler) SyncSourceRuns(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	runs, err := h.svc.ListSyncRuns(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runs)
}
