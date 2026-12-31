package im

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func withCaller(r *http.Request, caller *authpkg.CallerIdentity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authpkg.CallerKeyForTest(), caller))
}

func newHandlerMux(t *testing.T) (*Service, *http.ServeMux) {
	t.Helper()
	svc, _, _ := newTestService(t, true)
	h := NewHandler(svc)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/im/options", h.Options)
	mux.HandleFunc("GET /api/v1/im/webhook/{id}", h.Callback)
	mux.HandleFunc("POST /api/v1/im/webhook/{id}", h.Callback)
	mux.HandleFunc("GET /api/v1/im/channels", h.ListChannels)
	mux.HandleFunc("GET /api/v1/im/channels/{id}", h.GetChannel)
	mux.HandleFunc("PUT /api/v1/im/channels/{id}", h.PutChannel)
	mux.HandleFunc("DELETE /api/v1/im/channels/{id}", h.DeleteChannel)
	mux.HandleFunc("GET /api/v1/im/channels/{id}/health", h.ChannelHealth)
	mux.HandleFunc("POST /api/v1/im/messages", h.SendMessage)
	return svc, mux
}

func TestIMHandlerAdminAuthAndCRUD(t *testing.T) {
	svc, mux := newHandlerMux(t)
	deliverer := &fakeDeliverer{}
	svc.SetDeliverer(deliverer)

	// Public options.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/im/options", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) || !strings.Contains(rec.Body.String(), `"mock":true`) {
		t.Fatalf("options: %d %s", rec.Code, rec.Body.String())
	}

	// Admin endpoints require an admin caller.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/im/channels", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/im/channels", nil), &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2})
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d %s", rec.Code, rec.Body.String())
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	// Create channel through the API with write-only credentials.
	putBody := `{"platform":"mock","name":"测试通道","enabled":true,"credentials":{"token":"cb-secret"},"routes":[{"name":"default","match":{"default":true},"target":{"kind":"room","name":"!r:test","human":"lin"}}],"rateLimitPerMinute":30}`
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodPut, "/api/v1/im/channels/demo", bytes.NewBufferString(putBody)), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "cb-secret") {
		t.Fatal("credential value returned by API")
	}
	var view ChannelView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.ID != "demo" || view.CallbackPath != "/api/v1/im/webhook/demo" || !view.CredentialsSet["token"] {
		t.Fatalf("view: %v %+v", err, view)
	}
	// List returns the channel.
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/im/channels", nil), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":"demo"`) || strings.Contains(rec.Body.String(), "cb-secret") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	// Health.
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/im/channels/demo/health", nil), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("health: %d %s", rec.Code, rec.Body.String())
	}
	// Public webhook rejects malformed payloads (connector validation).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/im/webhook/demo", bytes.NewBufferString(`not-json`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad payload webhook: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/im/webhook/demo?token=cb-secret", bytes.NewBufferString(`{"messageId":"m1","senderId":"u","chatId":"c1","text":"hi"}`)))
	if rec.Code != http.StatusOK || len(deliverer.Calls()) != 1 {
		t.Fatalf("webhook: %d %s calls=%d", rec.Code, rec.Body.String(), len(deliverer.Calls()))
	}
	// Explicit outbound message.
	outBody := `{"channelId":"demo","target":{"id":"c1","kind":"chat"},"text":"通知"}`
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/im/messages", bytes.NewBufferString(outBody)), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("outbound: %d %s", rec.Code, rec.Body.String())
	}
	// Delete.
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodDelete, "/api/v1/im/channels/demo", nil), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	// Trailing JSON data is rejected.
	rec = httptest.NewRecorder()
	req = withCaller(httptest.NewRequest(http.MethodPut, "/api/v1/im/channels/x", bytes.NewBufferString(`{"platform":"mock"}{"x":1}`)), admin)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing data: %d %s", rec.Code, rec.Body.String())
	}
}
