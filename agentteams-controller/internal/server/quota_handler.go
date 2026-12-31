package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
)

// quotaHandler serves the quota and usage API. Every route is registered
// only when AGENTTEAMS_QUOTA_ENABLED is on, so a disabled deployment keeps
// its existing surface (404) unchanged.
type quotaHandler struct {
	svc *quota.Service
}

func newQuotaHandler(svc *quota.Service) *quotaHandler {
	return &quotaHandler{svc: svc}
}

func isFullQuotaAdmin(caller *authpkg.CallerIdentity) bool {
	return caller != nil && (caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager || caller.HumanPermissionLevel == 1)
}

// writeQuotaExceeded writes the unified quota_exceeded error body and maps the
// overage action to the HTTP status: block -> 409, throttle/pause -> 429.
func writeQuotaExceeded(w http.ResponseWriter, ex *quota.ExceededError) {
	if ex == nil {
		httputil.WriteError(w, http.StatusTooManyRequests, "quota exceeded")
		return
	}
	status := http.StatusTooManyRequests
	if ex.Overage == quota.OverageBlock || ex.Overage == quota.OverageDegrade {
		status = http.StatusConflict
	}
	if status == http.StatusTooManyRequests && ex.ResetAt != "" {
		if reset, err := time.Parse(time.RFC3339, ex.ResetAt); err == nil {
			if secs := int(time.Until(reset).Seconds()); secs > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(secs))
			} else {
				w.Header().Set("Retry-After", "1")
			}
		}
	}
	httputil.WriteJSON(w, status, map[string]any{
		"error":     "quota_exceeded",
		"code":      "quota_exceeded",
		"message":   ex.Message,
		"dimension": ex.Dimension,
		"limit":     ex.Limit,
		"used":      ex.Used,
		"window":    ex.Window,
		"resetAt":   ex.ResetAt,
		"action":    ex.Action,
		"overage":   ex.Overage,
		"level":     ex.Level,
		"subject":   ex.Subject,
	})
}

// writeQuotaFailure maps quota storage/CAS failures to a fail-closed 503.
func writeQuotaFailure(w http.ResponseWriter, err error) {
	detail := "quota service unavailable"
	if errors.Is(err, quota.ErrUnavailable) {
		detail = "quota storage unavailable; request rejected (fail closed)"
	}
	httputil.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error":   "quota_unavailable",
		"code":    "quota_unavailable",
		"message": detail,
	})
}

// quotaScopeAllowsRead enforces the caller scope for quota/usage reads.
// Admin/Manager see everything; team leaders and L2 humans only their teams
// (and their own Human subject); workers are denied by the authorizer.
func quotaScopeAllowsRead(caller *authpkg.CallerIdentity, subject quota.Subject, team string) bool {
	if caller == nil {
		return false
	}
	if isFullQuotaAdmin(caller) {
		return true
	}
	switch caller.Role {
	case authpkg.RoleTeamLeader:
		return subject.Kind == quota.KindTeam && subject.Name == caller.Team
	case authpkg.RoleHuman:
		switch subject.Kind {
		case quota.KindTeam:
			return caller.TeamMatches(subject.Name)
		case quota.KindHuman:
			return subject.Name == caller.Username
		case quota.KindWorker:
			return caller.WorkerReadable(team, subject.Name)
		}
	}
	return false
}

func (h *quotaHandler) GetPolicy(w http.ResponseWriter, r *http.Request) {
	subject, err := quota.ParseSubject(r.PathValue("subjectKind") + "/" + r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if !quotaScopeAllowsRead(caller, subject, r.URL.Query().Get("team")) {
		writeError(w, http.StatusNotFound, "quota policy not found")
		return
	}
	policy, err := h.svc.GetPolicy(r.Context(), subject)
	if err != nil {
		writeQuotaFailure(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, policy)
}

func (h *quotaHandler) PutPolicy(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if !isFullQuotaAdmin(caller) {
		writeError(w, http.StatusForbidden, "admin required to modify quota policies")
		return
	}
	subject, err := quota.ParseSubject(r.PathValue("subjectKind") + "/" + r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var body struct {
		Revision *int64        `json:"revision"`
		Limits   []quota.Limit `json:"limits"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid quota policy request")
		return
	}
	if body.Revision == nil || *body.Revision < 0 {
		writeError(w, http.StatusBadRequest, "revision is required (0 for a new policy)")
		return
	}
	if body.Limits == nil {
		body.Limits = []quota.Limit{}
	}
	policy, err := h.svc.PutPolicy(r.Context(), subject, body.Limits, *body.Revision, caller.Username, caller.Role)
	if err != nil {
		switch {
		case errors.Is(err, quota.ErrConflict):
			httputil.WriteJSON(w, http.StatusConflict, map[string]any{"error": "revision_conflict", "code": "revision_conflict", "message": "quota policy changed; refresh and retry"})
		case errors.Is(err, quota.ErrUnavailable):
			writeQuotaFailure(w, err)
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	httputil.WriteJSON(w, http.StatusOK, policy)
}

func (h *quotaHandler) Status(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	subject, err := quota.ParseSubject(q.Get("subject"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "subject=Kind/name is required")
		return
	}
	team := q.Get("team")
	if team == "" && subject.Kind == quota.KindTeam {
		team = subject.Name
	}
	caller := authpkg.CallerFromContext(r.Context())
	if !quotaScopeAllowsRead(caller, subject, team) {
		writeError(w, http.StatusNotFound, "quota subject not found")
		return
	}
	status, err := h.svc.Status(r.Context(), subject, team)
	if err != nil {
		if errors.Is(err, quota.ErrUnavailable) {
			writeQuotaFailure(w, err)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, status)
}

func (h *quotaHandler) Usage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	caller := authpkg.CallerFromContext(r.Context())
	var query quota.UsageQuery
	var subjectFilter *quota.Subject
	if raw := strings.TrimSpace(q.Get("subject")); raw != "" {
		subject, err := quota.ParseSubject(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		team := q.Get("team")
		if team == "" && subject.Kind == quota.KindTeam {
			team = subject.Name
		}
		if !quotaScopeAllowsRead(caller, subject, team) {
			writeError(w, http.StatusNotFound, "usage subject not found")
			return
		}
		subjectFilter = &subject
	} else if !isFullQuotaAdmin(caller) {
		writeError(w, http.StatusBadRequest, "subject is required")
		return
	}
	query.Subject = subjectFilter
	query.Team = strings.TrimSpace(q.Get("team"))
	if query.Team != "" && !isFullQuotaAdmin(caller) {
		allowed := false
		if caller.Role == authpkg.RoleTeamLeader {
			allowed = caller.Team == query.Team
		} else if caller.Role == authpkg.RoleHuman {
			allowed = caller.TeamMatches(query.Team)
		}
		if !allowed {
			writeError(w, http.StatusNotFound, "team not found")
			return
		}
	}
	query.Dimension = strings.TrimSpace(q.Get("dimension"))
	if query.Dimension != "" && !quota.KnownDimension(query.Dimension) {
		writeError(w, http.StatusBadRequest, "unknown quota dimension")
		return
	}
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from must be RFC3339")
			return
		}
		query.From = t
	}
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "to must be RFC3339")
			return
		}
		query.To = t
	}
	query.Window = strings.TrimSpace(q.Get("window"))
	query.GroupBy = strings.TrimSpace(q.Get("groupBy"))
	query.Cursor = strings.TrimSpace(q.Get("cursor"))
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 200 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 200")
			return
		}
		query.Limit = n
	}
	result, err := h.svc.ListUsage(r.Context(), query)
	if err != nil {
		if errors.Is(err, quota.ErrUnavailable) {
			writeQuotaFailure(w, err)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, result)
}

func (h *quotaHandler) Reconcile(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if !isFullQuotaAdmin(caller) {
		writeError(w, http.StatusForbidden, "admin required")
		return
	}
	result, err := h.svc.Reconcile(r.Context(), caller.Username, caller.Role)
	if err != nil {
		writeQuotaFailure(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "ledgersScanned": result.LedgersScanned, "purgedReservations": result.PurgedReservations, "at": result.At})
}

type gatewayMeteringEvent struct {
	ID          string `json:"id"`
	TS          string `json:"ts"`
	SubjectKind string `json:"subjectKind"`
	SubjectName string `json:"subjectName"`
	Team        string `json:"team"`
	Dimension   string `json:"dimension"`
	Quantity    int64  `json:"quantity"`
	Source      string `json:"source"`
	Ref         string `json:"ref"`
	Actor       string `json:"actor"`
}

// GatewayMetering accepts metered model-gateway / Langfuse / Harness usage
// records. Events are idempotent by id so a gateway may retry safely.
func (h *quotaHandler) GatewayMetering(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if !isFullQuotaAdmin(caller) {
		writeError(w, http.StatusForbidden, "admin required")
		return
	}
	var body struct {
		Events []gatewayMeteringEvent `json:"events"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&body) != nil || decoder.Decode(new(any)) != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid metering request")
		return
	}
	if len(body.Events) == 0 || len(body.Events) > 1000 {
		writeError(w, http.StatusBadRequest, "events must contain 1..1000 entries")
		return
	}
	accepted, duplicates := 0, 0
	rejected := []map[string]any{}
	for i, item := range body.Events {
		kind := item.SubjectKind
		if kind == "" {
			if s, err := quota.ParseSubject(item.SubjectName); err == nil && item.SubjectKind == "" && strings.Contains(item.SubjectName, "/") {
				kind, item.SubjectName = s.Kind, s.Name
			}
		}
		subject := quota.Subject{Kind: kind, Name: item.SubjectName}
		if canonical, ok := canonicalQuotaKind(kind); ok {
			subject.Kind = canonical
		}
		if !subject.Valid() {
			rejected = append(rejected, map[string]any{"index": i, "error": "invalid subject"})
			continue
		}
		dim := item.Dimension
		if dim == "" {
			dim = quota.DimTokens
		}
		if !quota.KnownDimension(dim) || quota.IsGauge(dim) {
			rejected = append(rejected, map[string]any{"index": i, "error": "dimension must be a metered counter dimension"})
			continue
		}
		if item.Quantity == 0 || item.Quantity < -1<<60 || item.Quantity > 1<<60 {
			rejected = append(rejected, map[string]any{"index": i, "error": "quantity must be a non-zero safe integer"})
			continue
		}
		var ts time.Time
		if item.TS != "" {
			parsed, err := time.Parse(time.RFC3339, item.TS)
			if err != nil {
				rejected = append(rejected, map[string]any{"index": i, "error": "ts must be RFC3339"})
				continue
			}
			ts = parsed
		}
		source := item.Source
		if source == "" {
			source = "gateway"
		}
		created, _, err := h.svc.Record(r.Context(), quota.RecordRequest{
			EventID:   item.ID,
			TS:        ts,
			Subject:   subject,
			Team:      item.Team,
			Dimension: dim,
			Quantity:  item.Quantity,
			Source:    source,
			Ref:       item.Ref,
			Actor:     caller.Username,
			Role:      caller.Role,
		})
		if err != nil {
			if errors.Is(err, quota.ErrUnavailable) {
				writeQuotaFailure(w, err)
				return
			}
			rejected = append(rejected, map[string]any{"index": i, "error": err.Error()})
			continue
		}
		if created {
			accepted++
		} else {
			duplicates++
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"accepted": accepted, "duplicates": duplicates, "rejected": rejected})
}

func canonicalQuotaKind(kind string) (string, bool) {
	s, err := quota.ParseSubject(kind + "/x")
	if err != nil {
		return "", false
	}
	return s.Kind, true
}

// releaseTaskQuota releases the active-main-task quota reservation held by a
// terminal Task. Best effort: Reconcile purges leaked reservations after the
// reservation TTL if this call fails.
func (h *TaskHandler) releaseTaskQuota(ctx context.Context, id string) {
	if h.quota == nil || !h.quota.Enabled() {
		return
	}
	_ = h.quota.ReleaseRef(ctx, "task:"+id)
}
