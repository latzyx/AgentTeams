package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type serverIMDeliverer struct {
	mu    sync.Mutex
	calls []im.InboundDelivery
}

func (d *serverIMDeliverer) DeliverInbound(_ context.Context, delivery im.InboundDelivery) (im.DeliveryReceipt, error) {
	d.mu.Lock()
	d.calls = append(d.calls, delivery)
	d.mu.Unlock()
	return im.DeliveryReceipt{RoomID: "!room:test", SenderMatrixUserID: "@lin:test", HumanName: "lin"}, nil
}

func (d *serverIMDeliverer) Calls() []im.InboundDelivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]im.InboundDelivery(nil), d.calls...)
}

func TestIMRoutesFeatureFlagAndAdminAPI(t *testing.T) {
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	auth := promptFixtureTokens{
		"admin-token": {Role: authpkg.RoleAdmin, Username: "admin"},
		"human-token": {Role: authpkg.RoleHuman, Username: "lin", HumanPermissionLevel: 2},
	}
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")

	// Disabled by default: IM routes are not mounted at all.
	disabled := im.NewService(im.Config{Enabled: false}, im.NewMemoryStore(), im.NewMemorySecretStore())
	muxDisabled := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: mw, IM: disabled}).Mux
	rec := httptest.NewRecorder()
	muxDisabled.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/im/options", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled IM options: %d %s", rec.Code, rec.Body.String())
	}

	svc := im.NewService(im.Config{Enabled: true, MockMode: true}, im.NewMemoryStore(), im.NewMemorySecretStore())
	deliverer := &serverIMDeliverer{}
	svc.SetDeliverer(deliverer)
	if err := svc.SeedChannels(context.Background(), []im.ChannelConfig{{
		ID:          "demo",
		Platform:    im.PlatformMock,
		Enabled:     true,
		Credentials: map[string]string{"token": "cb-token"},
		Routes:      []im.Route{{Name: "default", Target: im.RouteTarget{Kind: "room", Name: "!room:test", Human: "lin"}}},
	}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mux := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: mw, IM: svc}).Mux

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/im/options", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("options: %d %s", rec.Code, rec.Body.String())
	}
	// Admin route requires admin role via the auth middleware.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/im/channels", nil)
	req.Header.Set("Authorization", "Bearer human-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human list channels: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/im/channels", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "cb-token") || !strings.Contains(rec.Body.String(), `"id":"demo"`) {
		t.Fatalf("admin list channels: %d %s", rec.Code, rec.Body.String())
	}
	// Public webhook delivers and responds.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/im/webhook/demo?token=cb-token",
		bytes.NewBufferString(`{"messageId":"m1","senderId":"wecom-u1","chatId":"chat-1","text":"部署"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}
	if len(deliverer.Calls()) != 1 || deliverer.Calls()[0].Message.Text != "部署" {
		t.Fatalf("deliveries: %+v", deliverer.Calls())
	}
	// Explicit outbound message.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/im/messages",
		bytes.NewBufferString(`{"channelId":"demo","target":{"id":"chat-1","kind":"chat"},"text":"回复"}`))
	req.Header.Set("Authorization", "Bearer admin-token")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("outbound: %d %s", rec.Code, rec.Body.String())
	}
}

type fakeMatrixSender struct {
	mu       sync.Mutex
	joined   []string
	messages []string
}

func (f *fakeMatrixSender) JoinRoom(_ context.Context, roomID, _ string) error {
	f.mu.Lock()
	f.joined = append(f.joined, roomID)
	f.mu.Unlock()
	return nil
}

func (f *fakeMatrixSender) SendMessage(_ context.Context, roomID, _ string, body string) error {
	f.mu.Lock()
	f.messages = append(f.messages, roomID+":"+body)
	f.mu.Unlock()
	return nil
}

func TestMatrixDelivererRoutesIntoExistingRoomsAndHumans(t *testing.T) {
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "wei", Namespace: "default"},
		Spec: v1beta1.HumanSpec{
			DisplayName:    "魏",
			IdentitySource: &v1beta1.IdentitySourceSpec{Issuer: "wecom", Subject: "wecom-u1"},
		},
		Status: v1beta1.HumanStatus{MatrixUserID: "@wei:test"},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "default"},
		Status:     v1beta1.TeamStatus{TeamRoomID: "!ops:test", LeaderDMRoomID: "!ops-dm:test"},
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "w1", Namespace: "default"},
		Status:     v1beta1.WorkerStatus{RoomID: "!w1:test"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(human, team, worker).Build()
	sender := &fakeMatrixSender{}
	deliverer := &MatrixDeliverer{
		client:    k8s,
		namespace: "default",
		sender:    sender,
		tokenFor:  func(context.Context, string) (string, error) { return "human-token", nil },
	}
	ctx := context.Background()

	// Identity resolved from the existing Human's identitySource.
	receipt, err := deliverer.DeliverInbound(ctx, im.InboundDelivery{
		Platform: im.PlatformWeCom,
		Message:  im.Message{ID: "m1", SenderID: "wecom-u1", Text: "hello team"},
		Route:    im.Route{Name: "default", Target: im.RouteTarget{Kind: "team", Name: "ops"}},
	})
	if err != nil {
		t.Fatalf("deliver team: %v", err)
	}
	if receipt.RoomID != "!ops:test" || receipt.SenderMatrixUserID != "@wei:test" || receipt.HumanName != "wei" {
		t.Fatalf("receipt: %+v", receipt)
	}
	if len(sender.joined) != 1 || sender.joined[0] != "!ops:test" || len(sender.messages) != 1 || sender.messages[0] != "!ops:test:hello team" {
		t.Fatalf("matrix calls: %+v %+v", sender.joined, sender.messages)
	}
	// Explicit Human + Leader DM + worker room.
	if _, err := deliverer.DeliverInbound(ctx, im.InboundDelivery{
		Platform: im.PlatformWeCom,
		Message:  im.Message{ID: "m2", SenderID: "unknown", Text: "dm"},
		Route:    im.Route{Name: "dm", Target: im.RouteTarget{Kind: "team", Name: "ops", Room: "leader-dm", Human: "wei"}},
	}); err != nil {
		t.Fatalf("deliver leader dm: %v", err)
	}
	if _, err := deliverer.DeliverInbound(ctx, im.InboundDelivery{
		Platform: im.PlatformWeCom,
		Message:  im.Message{ID: "m3", SenderID: "wecom-u1", Text: "worker"},
		Route:    im.Route{Name: "worker", Target: im.RouteTarget{Kind: "worker", Name: "w1"}},
	}); err != nil {
		t.Fatalf("deliver worker: %v", err)
	}
	if sender.messages[1] != "!ops-dm:test:dm" || sender.messages[2] != "!w1:test:worker" {
		t.Fatalf("unexpected rooms: %+v", sender.messages)
	}
	// Unbound sender without explicit Human is rejected with 403.
	_, err = deliverer.DeliverInbound(ctx, im.InboundDelivery{
		Platform: im.PlatformWeCom,
		Message:  im.Message{ID: "m4", SenderID: "stranger", Text: "x"},
		Route:    im.Route{Name: "default", Target: im.RouteTarget{Kind: "team", Name: "ops"}},
	})
	if im.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("expected 403 for unbound sender, got %v", err)
	}
	// Missing room target reports 404.
	_, err = deliverer.DeliverInbound(ctx, im.InboundDelivery{
		Platform: im.PlatformWeCom,
		Message:  im.Message{ID: "m5", SenderID: "wecom-u1", Text: "x"},
		Route:    im.Route{Name: "missing", Target: im.RouteTarget{Kind: "team", Name: "nope"}},
	})
	if im.StatusOf(err) != http.StatusNotFound {
		t.Fatalf("expected 404, got %v", err)
	}
}

func TestAppserviceRoomMessageRelayHook(t *testing.T) {
	k8s := wakeTestClient(newAppserviceTestScheme(t)).Build()
	router := service.NewMessageWakeRouter(k8s, "default", nil, nil)
	h := NewAppserviceHandler("hs-token", router)
	var relayed []string
	h.onRoomMessage = func(_ context.Context, roomID, sender, body, eventID string) {
		relayed = append(relayed, roomID+"|"+sender+"|"+body+"|"+eventID)
	}
	ev := matrixEvent{Type: "m.room.message", RoomID: "!room:test", EventID: "e1", Sender: "@worker:test"}
	ev.Content.Body = "agent reply"
	ev.Content.MsgType = "m.text"
	req := httptest.NewRequest(http.MethodPut, "/_matrix/app/v1/transactions/t1", txnBody(t, []matrixEvent{ev}))
	req.Header.Set("Authorization", "Bearer hs-token")
	rec := httptest.NewRecorder()
	h.HandleTransactions(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("transactions: %d %s", rec.Code, rec.Body.String())
	}
	if len(relayed) != 1 || relayed[0] != "!room:test|@worker:test|agent reply|e1" {
		t.Fatalf("relayed = %+v", relayed)
	}
	// Progress-only coordination events are not relayed.
	ev.Content.Progress = json.RawMessage(`true`)
	req = httptest.NewRequest(http.MethodPut, "/_matrix/app/v1/transactions/t2", txnBody(t, []matrixEvent{ev}))
	req.Header.Set("Authorization", "Bearer hs-token")
	rec = httptest.NewRecorder()
	h.HandleTransactions(rec, req)
	if rec.Code != http.StatusOK || len(relayed) != 1 {
		t.Fatalf("progress relayed: %d %q %+v", rec.Code, rec.Body.String(), relayed)
	}
}
