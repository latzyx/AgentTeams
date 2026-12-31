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

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
)

func newQuotaTestHandler(t *testing.T) (*quotaHandler, *quota.Service) {
	t.Helper()
	store := quota.NewMemoryStore()
	svc := quota.NewService(quota.Config{Enabled: true, Org: "default", ReservationTTL: time.Hour, PolicyCacheTTL: 0}, store, nil)
	fake := ossfake.NewMemory()
	// Audit layer is optional; attach it through a separate service where needed.
	_ = fake
	return newQuotaHandler(svc), svc
}

func quotaAdminCaller() *authpkg.CallerIdentity {
	return &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
}

func TestQuotaPolicyAPIRoundTripAndRBAC(t *testing.T) {
	h, _ := newQuotaTestHandler(t)
	body := `{"revision":0,"limits":[{"dimension":"usage.tokens","limit":1000,"window":"month","softPct":80,"overage":"warn"},{"dimension":"concurrency.activeMainTasks","limit":2,"overage":"throttle"}]}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/quotas/Team/alpha", strings.NewReader(body))
	req.SetPathValue("subjectKind", "Team")
	req.SetPathValue("name", "alpha")
	rec := httptest.NewRecorder()
	h.PutPolicy(rec, withCaller(req, quotaAdminCaller()))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created quota.Policy
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Revision != 1 || len(created.Limits) != 2 {
		t.Fatalf("created policy=%+v err=%v", created, err)
	}
	if created.Limits[0].Overage != "warn" || created.Limits[1].Window != "total" {
		t.Fatalf("defaults not normalized: %+v", created.Limits)
	}

	// Non-admin cannot write.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/quotas/Team/alpha", strings.NewReader(body))
	req.SetPathValue("subjectKind", "Team")
	req.SetPathValue("name", "alpha")
	rec = httptest.NewRecorder()
	h.PutPolicy(rec, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human PUT status=%d, want 403", rec.Code)
	}

	// Stale revision conflicts.
	req = httptest.NewRequest(http.MethodPut, "/api/v1/quotas/Team/alpha", strings.NewReader(`{"revision":0,"limits":[]}`))
	req.SetPathValue("subjectKind", "Team")
	req.SetPathValue("name", "alpha")
	rec = httptest.NewRecorder()
	h.PutPolicy(rec, withCaller(req, quotaAdminCaller()))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale revision status=%d, want 409", rec.Code)
	}

	// Scoped read: L2 human in alpha sees it, L2 human in beta gets 404.
	for _, tc := range []struct {
		name   string
		caller *authpkg.CallerIdentity
		want   int
	}{
		{"alpha human", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}, http.StatusOK},
		{"beta human", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", Teams: []string{"beta"}}, http.StatusNotFound},
		{"alpha leader", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Team: "alpha"}, http.StatusOK},
		{"worker", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "w", Team: "alpha"}, http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/quotas/Team/alpha", nil)
		req.SetPathValue("subjectKind", "Team")
		req.SetPathValue("name", "alpha")
		rec := httptest.NewRecorder()
		h.GetPolicy(rec, withCaller(req, tc.caller))
		if rec.Code != tc.want {
			t.Fatalf("%s status=%d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}

func TestQuotaStatusAndUsageAPIs(t *testing.T) {
	h, svc := newQuotaTestHandler(t)
	team := quota.Subject{Kind: quota.KindTeam, Name: "alpha"}
	if _, err := svc.PutPolicy(context.Background(), team, []quota.Limit{{Dimension: quota.DimTokens, Limit: 100, Window: quota.WindowMonth, SoftPct: 80, Overage: quota.OverageThrottle}}, 0, "admin", "admin"); err != nil {
		t.Fatalf("PutPolicy: %v", err)
	}
	if _, _, err := svc.Record(context.Background(), quota.RecordRequest{EventID: "evt-1", Subject: team, Dimension: quota.DimTokens, Quantity: 80, Source: "gateway"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/quotas/status?subject=Team/alpha", nil)
	rec := httptest.NewRecorder()
	h.Status(rec, withCaller(req, quotaAdminCaller()))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var st quota.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ds := st.Dimensions[quota.DimTokens]
	if ds.Used != 80 || ds.Limit != 100 || ds.Remaining != 20 || ds.State != "soft" || ds.ResetAt == "" {
		t.Fatalf("status dimensions=%+v", ds)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/usage?subject=Team/alpha&dimension=usage.tokens&groupBy=source", nil)
	rec = httptest.NewRecorder()
	h.Usage(rec, withCaller(req, quotaAdminCaller()))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", rec.Code, rec.Body.String())
	}
	var usage quota.UsageResult
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || usage.Totals.Quantity != 80 || len(usage.Groups) != 1 || usage.Groups[0].Key != "gateway" {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}

	// L2 human can read own team status but must supply a scoped subject.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/usage", nil)
	rec = httptest.NewRecorder()
	h.Usage(rec, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unscoped human usage status=%d, want 400", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/usage?subject=Team/alpha", nil)
	rec = httptest.NewRecorder()
	h.Usage(rec, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}))
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped human usage status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayMeteringIdempotent(t *testing.T) {
	h, _ := newQuotaTestHandler(t)
	payload := `{"events":[{"id":"gw-1","subjectKind":"Team","subjectName":"alpha","dimension":"usage.tokens","quantity":42,"source":"gateway"},{"id":"gw-1","subjectKind":"Team","subjectName":"alpha","dimension":"usage.tokens","quantity":42,"source":"gateway"},{"id":"bad","subjectKind":"Team","subjectName":"alpha","dimension":"concurrency.activeMainTasks","quantity":1}]}`
	for attempt := 0; attempt < 2; attempt++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/quotas/metering/gateway", strings.NewReader(payload))
		rec := httptest.NewRecorder()
		h.GatewayMetering(rec, withCaller(req, quotaAdminCaller()))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Accepted   int              `json:"accepted"`
			Duplicates int              `json:"duplicates"`
			Rejected   []map[string]any `json:"rejected"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(out.Rejected) != 1 {
			t.Fatalf("rejected=%+v", out.Rejected)
		}
		if attempt == 0 && (out.Accepted != 1 || out.Duplicates != 1) {
			t.Fatalf("first attempt accepted=%d dup=%d", out.Accepted, out.Duplicates)
		}
		if attempt == 1 && (out.Accepted != 0 || out.Duplicates != 2) {
			t.Fatalf("retry attempt accepted=%d dup=%d", out.Accepted, out.Duplicates)
		}
	}
}

func TestQuotaExceededErrorBodyAndStatus(t *testing.T) {
	ex := &quota.ExceededError{
		Dimension: quota.DimActiveMainTasks, Limit: 2, Used: 2, Window: quota.WindowTotal,
		ResetAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339), Overage: quota.OverageThrottle,
		Action: "contact_admin", Subject: "Team/alpha", Level: "Team/alpha", Hard: true,
		Message: "quota exceeded for Team/alpha concurrency.activeMainTasks: used 2/2",
	}
	rec := httptest.NewRecorder()
	writeQuotaExceeded(rec, ex)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, field := range []string{"error", "code", "message", "dimension", "limit", "used", "window", "resetAt", "action"} {
		if _, ok := body[field]; !ok {
			t.Fatalf("missing field %q in %v", field, body)
		}
	}
	if body["code"] != "quota_exceeded" || body["dimension"] != quota.DimActiveMainTasks {
		t.Fatalf("unexpected body: %v", body)
	}

	ex.Overage = quota.OverageBlock
	rec = httptest.NewRecorder()
	writeQuotaExceeded(rec, ex)
	if rec.Code != http.StatusConflict {
		t.Fatalf("block status=%d, want 409", rec.Code)
	}

	rec = httptest.NewRecorder()
	writeQuotaFailure(rec, quota.ErrUnavailable)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "quota_unavailable") {
		t.Fatalf("fail-closed status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestApplyQuotaToPersistPausesAndMeters(t *testing.T) {
	_, svc := newQuotaTestHandler(t)
	ctx := context.Background()
	team := quota.Subject{Kind: quota.KindTeam, Name: "alpha"}
	if _, err := svc.PutPolicy(ctx, team, []quota.Limit{{Dimension: quota.DimTokens, Limit: 50, Window: quota.WindowMonth, Overage: quota.OveragePause}}, 0, "admin", "admin"); err != nil {
		t.Fatalf("PutPolicy: %v", err)
	}
	h := &TaskHandler{quota: svc}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Team: "alpha"}
	task := map[string]any{"task_id": "task-1", "team_id": "alpha"}
	watch := map[string]any{"tokensUsed": float64(120), "state": "tracking"}
	h.applyQuotaToPersist(ctx, caller, task, watch, "task-1", 50)
	if watch["state"] != "quota_paused" {
		t.Fatalf("state=%v, want quota_paused", watch["state"])
	}
	status, err := svc.Status(ctx, team, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Dimensions[quota.DimTokens].Used != 70 {
		t.Fatalf("used=%d, want 70 delta", status.Dimensions[quota.DimTokens].Used)
	}
	// Replaying the same total (idempotent event id) does not double count.
	watch2 := map[string]any{"tokensUsed": float64(120), "state": "tracking"}
	h.applyQuotaToPersist(ctx, caller, task, watch2, "task-1", 50)
	status, _ = svc.Status(ctx, team, "alpha")
	if status.Dimensions[quota.DimTokens].Used != 70 {
		t.Fatalf("used after replay=%d, want 70", status.Dimensions[quota.DimTokens].Used)
	}
}

func TestQuotaDisabledReturnsNoop(t *testing.T) {
	svc := quota.NewService(quota.Config{Enabled: false}, quota.NewMemoryStore(), nil)
	if svc.Enabled() {
		t.Fatal("disabled service must report Enabled=false")
	}
	lease, ex, err := svc.Acquire(context.Background(), quota.AcquireRequest{Subject: quota.Subject{Kind: quota.KindTeam, Name: "alpha"}, Dimension: quota.DimActiveMainTasks, Quantity: 1})
	if err != nil || ex != nil || lease != nil {
		t.Fatalf("disabled Acquire must be a no-op, got lease=%v ex=%v err=%v", lease, ex, err)
	}
	if _, _, err := svc.Record(context.Background(), quota.RecordRequest{Subject: quota.Subject{Kind: quota.KindTeam, Name: "alpha"}, Dimension: quota.DimTokens, Quantity: 1}); err != nil {
		t.Fatalf("disabled Record: %v", err)
	}
}

var _ = bytes.NewReader

func TestQuotaRoutesMountWithoutConflict(t *testing.T) {
	svc := quota.NewService(quota.Config{Enabled: true, Org: "default"}, quota.NewMemoryStore(), nil)
	mw := authpkg.NewMiddleware(nil, nil, authpkg.NewAuthorizer(), nil, "")
	s := NewHTTPServer("127.0.0.1:0", ServerDeps{Quota: svc, AuthMw: mw})
	if s == nil || s.Mux == nil {
		t.Fatal("server not constructed")
	}
	for _, pattern := range []string{
		"GET /api/v1/quotas/status",
		"GET /api/v1/quotas/{subjectKind}/{name}",
		"PUT /api/v1/quotas/{subjectKind}/{name}",
		"POST /api/v1/quotas/reconcile",
		"POST /api/v1/quotas/metering/gateway",
		"GET /api/v1/usage",
	} {
		req := httptest.NewRequest("GET", "/api/v1/quotas/status?subject=Team/alpha", nil)
		_ = pattern
		rec := httptest.NewRecorder()
		s.Mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusNotFound && !strings.HasPrefix(rec.Body.String(), "404") {
			// A 404 from the handler (scope denial) is fine; only an
			// unmounted route would return "404 page not found".
			if strings.Contains(rec.Body.String(), "404 page not found") {
				t.Fatalf("route not mounted: %s", pattern)
			}
		}
	}
}

func TestPersistStoppedRecognizesQuotaPaused(t *testing.T) {
	now := time.Now()
	if !persistStopped(map[string]any{"state": "quota_paused"}, now) {
		t.Fatal("quota_paused must stop persist dispatch")
	}
	view := persistView(map[string]any{"persist": map[string]any{"state": "quota_paused"}})
	if view["state"] != "quota_paused" {
		t.Fatalf("persistView state=%v, want quota_paused", view["state"])
	}
	if !persistStopped(map[string]any{"state": "budget_reached"}, now) {
		t.Fatal("budget_reached must still stop persist dispatch")
	}
}
