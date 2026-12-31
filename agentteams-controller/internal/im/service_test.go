package im

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubConnector struct {
	platform string
	mu       sync.Mutex
	sent     []OutboundMessage
	failLeft int32
	permErr  bool
	delay    time.Duration
}

func (c *stubConnector) Platform() string { return c.platform }

func (c *stubConnector) ValidateConfig(cfg *ChannelConfig) error {
	if cfg == nil {
		return Errorf(http.StatusBadRequest, "nil config")
	}
	return nil
}

func (c *stubConnector) HandleCallback(_ context.Context, cfg *ChannelConfig, req CallbackRequest) (*CallbackResult, error) {
	if req.Method == http.MethodGet {
		return &CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: []byte("ok")}, nil
	}
	var in struct {
		MessageID string `json:"messageId"`
		SenderID  string `json:"senderId"`
		ChatID    string `json:"chatId"`
		ChatType  string `json:"chatType"`
		Text      string `json:"text"`
	}
	if err := json.Unmarshal(req.Body, &in); err != nil {
		return nil, Errorf(http.StatusBadRequest, "bad json")
	}
	chatID := in.ChatID
	if chatID == "" {
		chatID = in.SenderID
	}
	return &CallbackResult{
		Status:      http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{}`),
		Messages: []Message{{
			ID:       in.MessageID,
			SenderID: in.SenderID,
			ChatID:   chatID,
			ChatType: NormalizeChatType(in.ChatType),
			Text:     in.Text,
		}},
	}, nil
}

func (c *stubConnector) Send(_ context.Context, _ *ChannelConfig, target OutboundTarget, msg OutboundMessage) (SendResult, error) {
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	if c.permErr {
		return SendResult{}, Errorf(http.StatusUnauthorized, "permanent failure")
	}
	if atomic.AddInt32(&c.failLeft, -1) >= 0 {
		return SendResult{}, Errorf(http.StatusBadGateway, "transient failure")
	}
	c.mu.Lock()
	c.sent = append(c.sent, msg)
	c.mu.Unlock()
	return SendResult{MessageID: "stub-1"}, nil
}

func (c *stubConnector) Health(_ context.Context, _ *ChannelConfig) HealthStatus {
	return HealthStatus{Platform: c.platform, Configured: true, OK: true}
}

func (c *stubConnector) Sent() []OutboundMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]OutboundMessage(nil), c.sent...)
}

type fakeDeliverer struct {
	mu      sync.Mutex
	calls   []InboundDelivery
	receipt DeliveryReceipt
	err     error
	block   chan struct{}
}

func (d *fakeDeliverer) DeliverInbound(ctx context.Context, delivery InboundDelivery) (DeliveryReceipt, error) {
	if d.block != nil {
		select {
		case <-d.block:
		case <-ctx.Done():
			return DeliveryReceipt{}, ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, delivery)
	if d.err != nil {
		return DeliveryReceipt{}, d.err
	}
	receipt := d.receipt
	if receipt.RoomID == "" {
		receipt = DeliveryReceipt{RoomID: "!room:test", SenderMatrixUserID: "@bridge:test", HumanName: "bridge"}
	}
	return receipt, nil
}

func (d *fakeDeliverer) Calls() []InboundDelivery {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]InboundDelivery(nil), d.calls...)
}

var registerStubOnce sync.Once

func registerStubPlatforms() {
	registerStubOnce.Do(func() {
		Register(PlatformMock, func() Connector { return &stubConnector{platform: PlatformMock} })
		Register("stub-plain", func() Connector { return &stubConnector{platform: "stub-plain"} })
		Register("stub-retry", func() Connector { return &stubConnector{platform: "stub-retry"} })
	})
}

func newTestService(t *testing.T, mock bool) (*Service, *MemoryStore, *MemorySecretStore) {
	t.Helper()
	registerStubPlatforms()
	store := NewMemoryStore()
	secrets := NewMemorySecretStore()
	svc := NewService(Config{Enabled: true, MockMode: mock}, store, secrets)
	svc.retryBackoff = time.Millisecond
	return svc, store, secrets
}

func TestSeedAndCredentialMaskingAndConflict(t *testing.T) {
	svc, store, _ := newTestService(t, true)
	ctx := context.Background()
	err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID:       "support",
		Platform: "stub-plain",
		Enabled:  true,
		Credentials: map[string]string{
			"token": "super-secret-token",
		},
		Options: map[string]string{"apiBase": "http://example.invalid"},
		Routes:  []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!room:test"}}},
	}})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	raw, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := MarshalState(raw)
	if strings.Contains(string(doc), "super-secret-token") {
		t.Fatal("credential value leaked into state document")
	}
	if strings.Contains(string(doc), `"credentials"`) {
		t.Fatal("credentials field persisted in state document")
	}
	view, err := svc.Channel(ctx, "support")
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if len(view.CredentialFields) != 1 || view.CredentialFields[0] != "token" || !view.CredentialsSet["token"] {
		t.Fatalf("credential view: %+v", view)
	}
	if strings.Contains(mustJSON(t, view), "super-secret-token") {
		t.Fatal("credential value leaked in API view")
	}

	// Updating without credentials keeps them; "***" keeps them; "" clears.
	enabled := false
	_, err = svc.PutChannel(ctx, "support", ChannelInput{
		Platform: "stub-plain",
		Enabled:  &enabled,
		Routes:   []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!room:test"}}},
		Options:  map[string]string{"apiBase": "http://example.invalid"},
	}, "admin")
	if err != nil {
		t.Fatalf("update keep: %v", err)
	}
	creds, _ := svc.loadCredentials(ctx, "support")
	if creds["token"] != "super-secret-token" {
		t.Fatalf("credentials lost on update: %+v", creds)
	}
	_, err = svc.PutChannel(ctx, "support", ChannelInput{
		Platform:    "stub-plain",
		Credentials: map[string]string{"token": "***"},
		Routes:      []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!room:test"}}},
	}, "admin")
	if err != nil {
		t.Fatalf("update mask: %v", err)
	}
	creds, _ = svc.loadCredentials(ctx, "support")
	if creds["token"] != "super-secret-token" {
		t.Fatalf("masked update overwrote credential: %+v", creds)
	}
	_, err = svc.PutChannel(ctx, "support", ChannelInput{
		Platform:    "stub-plain",
		Credentials: map[string]string{"token": ""},
		Routes:      []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!room:test"}}},
	}, "admin")
	if err != nil {
		t.Fatalf("update clear: %v", err)
	}
	creds, _ = svc.loadCredentials(ctx, "support")
	if creds["token"] != "" {
		t.Fatalf("credential not cleared: %+v", creds)
	}
	// Platform is immutable on update.
	if _, err := svc.PutChannel(ctx, "support", ChannelInput{Platform: PlatformMock, Routes: []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!r:x"}}}}, "admin"); StatusOf(err) != http.StatusConflict {
		t.Fatalf("expected 409 on platform change, got %v", err)
	}
	if err := svc.DeleteChannel(ctx, "support", "admin"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := svc.Channel(ctx, "support"); StatusOf(err) != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %v", err)
	}
}

func TestMockPlatformRequiresExplicitFlag(t *testing.T) {
	svc, _, _ := newTestService(t, false)
	_, err := svc.PutChannel(context.Background(), "m", ChannelInput{Platform: PlatformMock}, "admin")
	if StatusOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "AGENTTEAMS_IM_MOCK") {
		t.Fatalf("expected mock gate error, got %v", err)
	}
}

func TestInboundRoutingDedupBindingsAndRelay(t *testing.T) {
	svc, store, _ := newTestService(t, true)
	ctx := context.Background()
	deliverer := &fakeDeliverer{}
	svc.SetDeliverer(deliverer)
	if err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID:       "mock-chat",
		Platform: PlatformMock,
		Enabled:  true,
		Routes: []Route{
			{Name: "vip", Match: RouteMatch{SenderIDs: []string{"vip-user"}}, Target: RouteTarget{Kind: "team", Name: "alpha", Human: "lin"}},
			{Name: "default", Match: RouteMatch{Default: true}, Target: RouteTarget{Kind: "worker", Name: "w1"}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"messageId":"m1","senderId":"vip-user","chatId":"chat-1","chatType":"group","text":"部署一下"}`)
	if _, err := svc.HandleCallback(ctx, "mock-chat", CallbackRequest{Method: http.MethodPost, Body: body}); err != nil {
		t.Fatalf("callback: %v", err)
	}
	if _, err := svc.HandleCallback(ctx, "mock-chat", CallbackRequest{Method: http.MethodPost, Body: body}); err != nil {
		t.Fatalf("duplicate callback: %v", err)
	}
	calls := deliverer.Calls()
	if len(calls) != 1 {
		t.Fatalf("expected dedup to deliver once, got %d", len(calls))
	}
	if calls[0].Route.Name != "vip" || calls[0].Route.Target.Name != "alpha" || calls[0].Message.Text != "部署一下" {
		t.Fatalf("unexpected delivery: %+v", calls[0])
	}
	st, _ := store.Load(ctx)
	if len(st.Bindings) != 1 || st.Bindings[0].RoomID != "!room:test" || st.Bindings[0].ChatID != "chat-1" || st.Bindings[0].SenderMatrixUserID != "@bridge:test" {
		t.Fatalf("bindings: %+v", st.Bindings)
	}

	// Relay agent reply back to the bound group chat.
	if err := svc.RelayFromMatrix(ctx, "!room:test", "@worker:test", "部署完成", "evt-1"); err != nil {
		t.Fatalf("relay: %v", err)
	}
	if err := svc.RelayFromMatrix(ctx, "!room:test", "@worker:test", "部署完成", "evt-1"); err != nil {
		t.Fatalf("relay duplicate: %v", err)
	}
	// Echo from the bound Human identity is skipped.
	if err := svc.RelayFromMatrix(ctx, "!room:test", "@bridge:test", "echo", "evt-2"); err != nil {
		t.Fatalf("relay human echo: %v", err)
	}
	conn, _ := svc.connectorFor(PlatformMock)
	sent := conn.(*stubConnector).Sent()
	if len(sent) != 1 || sent[0].Text != "部署完成" {
		t.Fatalf("relay sends = %+v", sent)
	}

	// Default route matches a different sender.
	body2 := []byte(`{"messageId":"m2","senderId":"other","chatId":"chat-2","text":"hello"}`)
	if _, err := svc.HandleCallback(ctx, "mock-chat", CallbackRequest{Method: http.MethodPost, Body: body2}); err != nil {
		t.Fatalf("callback 2: %v", err)
	}
	calls = deliverer.Calls()
	if len(calls) != 2 || calls[1].Route.Name != "default" || calls[1].Route.Target.Name != "w1" {
		t.Fatalf("default route: %+v", calls)
	}

	// Explicit outbound send.
	res, err := svc.Send(ctx, "mock-chat", OutboundTarget{ID: "chat-1", Kind: "chat"}, OutboundMessage{Text: "通知"}, "admin")
	if err != nil || res.MessageID == "" {
		t.Fatalf("explicit send: %v %+v", err, res)
	}
}

func TestWhitelistRoutePrefixAndRateLimit(t *testing.T) {
	svc, _, _ := newTestService(t, true)
	ctx := context.Background()
	deliverer := &fakeDeliverer{}
	svc.SetDeliverer(deliverer)
	if err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID:       "limited",
		Platform: PlatformMock,
		Enabled:  true,
		Whitelist: Whitelist{
			SenderIDs: []string{"u1"},
			ChatIDs:   []string{"c1"},
		},
		RateLimitPerMinute: 2,
		Routes: []Route{
			{Name: "cmd", Match: RouteMatch{Prefixes: []string{"/ask"}}, Target: RouteTarget{Kind: "room", Name: "!ask:test"}},
			{Name: "default", Match: RouteMatch{Default: true}, Target: RouteTarget{Kind: "room", Name: "!general:test"}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	// Non-whitelisted sender and chat are dropped.
	for _, body := range []string{
		`{"messageId":"w1","senderId":"u2","chatId":"c1","text":"hi"}`,
		`{"messageId":"w2","senderId":"u1","chatId":"c2","text":"hi"}`,
	} {
		if _, err := svc.HandleCallback(ctx, "limited", CallbackRequest{Method: http.MethodPost, Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(deliverer.Calls()) != 0 {
		t.Fatalf("whitelist failed: %+v", deliverer.Calls())
	}
	// Prefix route then default; third message exceeds rate limit.
	for i, body := range []string{
		`{"messageId":"r1","senderId":"u1","chatId":"c1","text":"/ask something"}`,
		`{"messageId":"r2","senderId":"u1","chatId":"c1","text":"normal"}`,
		`{"messageId":"r3","senderId":"u1","chatId":"c1","text":"over limit"}`,
	} {
		if _, err := svc.HandleCallback(ctx, "limited", CallbackRequest{Method: http.MethodPost, Body: []byte(body)}); err != nil {
			t.Fatalf("callback %d: %v", i, err)
		}
	}
	calls := deliverer.Calls()
	if len(calls) != 2 {
		t.Fatalf("rate limit expected 2 deliveries, got %d", len(calls))
	}
	if calls[0].Route.Name != "cmd" || calls[0].Route.Target.Name != "!ask:test" || calls[1].Route.Name != "default" {
		t.Fatalf("route selection: %+v", calls)
	}
}

func TestSkippedInboundDoesNotMarkDedupOnDeliveryFailure(t *testing.T) {
	svc, _, _ := newTestService(t, true)
	ctx := context.Background()
	deliverer := &fakeDeliverer{err: Errorf(http.StatusBadGateway, "matrix down")}
	svc.SetDeliverer(deliverer)
	if err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID: "retry-cb", Platform: PlatformMock, Enabled: true,
		Routes: []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!r:x"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"messageId":"m1","senderId":"u","text":"hi"}`)
	if _, err := svc.HandleCallback(ctx, "retry-cb", CallbackRequest{Method: http.MethodPost, Body: body}); err == nil {
		t.Fatal("expected delivery failure")
	}
	deliverer.err = nil
	if _, err := svc.HandleCallback(ctx, "retry-cb", CallbackRequest{Method: http.MethodPost, Body: body}); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if len(deliverer.Calls()) != 2 {
		t.Fatalf("expected redelivery attempt, got %d", len(deliverer.Calls()))
	}
}

func TestSendRetryRules(t *testing.T) {
	svc, _, _ := newTestService(t, true)
	ctx := context.Background()
	svc.retryBackoff = time.Millisecond
	if err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID: "retry-send", Platform: "stub-retry", Enabled: true,
		Routes: []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!r:x"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	conn, _ := svc.connectorFor("stub-retry")
	stub := conn.(*stubConnector)
	stub.failLeft = 1 // first attempt fails 502, second succeeds
	if _, err := svc.Send(ctx, "retry-send", OutboundTarget{ID: "u"}, OutboundMessage{Text: "hello"}, "admin"); err != nil {
		t.Fatalf("expected retry success: %v", err)
	}
	if len(stub.Sent()) != 1 {
		t.Fatalf("sent = %+v", stub.Sent())
	}
	// Permanent 4xx is not retried.
	stub2 := &stubConnector{platform: "stub-retry", permErr: true}
	res, err := svc.sendWithRetry(ctx, stub2, &ChannelConfig{ID: "x"}, OutboundTarget{ID: "u"}, OutboundMessage{Text: "x"})
	if err == nil || res.MessageID != "" {
		t.Fatal("expected permanent error")
	}
}

func TestConcurrentDuplicateCallbacksDeliverOnce(t *testing.T) {
	svc, _, _ := newTestService(t, true)
	ctx := context.Background()
	deliverer := &fakeDeliverer{block: make(chan struct{})}
	svc.SetDeliverer(deliverer)
	if err := svc.SeedChannels(ctx, []ChannelConfig{{
		ID: "conc", Platform: PlatformMock, Enabled: true,
		Routes: []Route{{Name: "default", Target: RouteTarget{Kind: "room", Name: "!r:x"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"messageId":"same","senderId":"u","chatId":"c","text":"hello"}`)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.HandleCallback(ctx, "conc", CallbackRequest{Method: http.MethodPost, Body: body})
			errs <- err
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(deliverer.block)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent callback failed: %v", err)
		}
	}
	if len(deliverer.Calls()) != 1 {
		t.Fatalf("concurrent duplicates delivered %d times", len(deliverer.Calls()))
	}
}

func TestServiceValidationAndErrorStatus(t *testing.T) {
	svc, _, _ := newTestService(t, true)
	ctx := context.Background()
	if _, err := svc.HandleCallback(ctx, "missing", CallbackRequest{Method: http.MethodPost}); StatusOf(err) != http.StatusNotFound {
		t.Fatalf("missing channel: %v", err)
	}
	// Invalid route validation.
	var bad error
	_, bad = svc.PutChannel(ctx, "bad-id!", ChannelInput{Platform: PlatformMock}, "admin")
	if StatusOf(bad) != http.StatusBadRequest {
		t.Fatalf("invalid id: %v", bad)
	}
	_, bad = svc.PutChannel(ctx, "bad-target", ChannelInput{Platform: PlatformMock, Routes: []Route{{Name: "r", Target: RouteTarget{Kind: "nope", Name: "x"}}}}, "admin")
	if StatusOf(bad) != http.StatusBadRequest {
		t.Fatalf("invalid target: %v", bad)
	}
	_, bad = svc.PutChannel(ctx, "bad-room", ChannelInput{Platform: PlatformMock, Routes: []Route{{Name: "r", Target: RouteTarget{Kind: "room", Name: "not-a-room"}}}}, "admin")
	if StatusOf(bad) != http.StatusBadRequest {
		t.Fatalf("invalid room: %v", bad)
	}
	// Disabled channel rejects callbacks and sends.
	if err := svc.SeedChannels(ctx, []ChannelConfig{{ID: "off", Platform: PlatformMock, Enabled: false, Routes: []Route{{Name: "r", Target: RouteTarget{Kind: "room", Name: "!r:x"}}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.HandleCallback(ctx, "off", CallbackRequest{Method: http.MethodPost, Body: []byte(`{"text":"hi"}`)}); StatusOf(err) != http.StatusNotFound {
		t.Fatalf("disabled callback: %v", err)
	}
	if _, err := svc.Send(ctx, "off", OutboundTarget{ID: "u"}, OutboundMessage{Text: "hi"}, "admin"); StatusOf(err) != http.StatusConflict {
		t.Fatalf("disabled send: %v", err)
	}
	// Health reports disabled.
	health, err := svc.Health(ctx, "off")
	if err != nil || health.OK || health.Enabled {
		t.Fatalf("health: %v %+v", err, health)
	}
	// Retryable classification sanity.
	if retryableSendError(Errorf(http.StatusBadRequest, "bad")) {
		t.Fatal("400 must not be retried")
	}
	if !retryableSendError(Errorf(http.StatusBadGateway, "bad")) {
		t.Fatal("502 must be retried")
	}
	if !retryableSendError(errors.New("network")) {
		t.Fatal("network errors must be retried")
	}
	_ = url.Values{}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
