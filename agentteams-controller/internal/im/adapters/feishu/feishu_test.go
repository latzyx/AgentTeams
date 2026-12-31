package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

func testFeishuChannel(apiBase string) *im.ChannelConfig {
	return &im.ChannelConfig{
		ID:       "feishu-test",
		Platform: Platform,
		Options:  map[string]string{"apiBase": apiBase},
		Credentials: map[string]string{
			"appId":             "cli_1",
			"appSecret":         "sec_1",
			"verificationToken": "verify-token",
			"encryptKey":        "encrypt-key",
		},
	}
}

func signedHeaders(body []byte) http.Header {
	ts, nonce := "1700000000", "nonce-1"
	return http.Header{
		"X-Lark-Request-Timestamp": {ts},
		"X-Lark-Request-Nonce":     {nonce},
		"X-Lark-Signature":         {imcrypto.FeishuSignature(ts, nonce, "encrypt-key", body)},
	}
}

func TestFeishuChallengeAndSignature(t *testing.T) {
	conn := &Connector{}
	cfg := testFeishuChannel("http://127.0.0.1:1")
	challenge, _ := json.Marshal(map[string]string{"challenge": "ch-1", "token": "verify-token", "type": "url_verification"})
	body, _ := json.Marshal(map[string]string{"encrypt": mustEncrypt(t, "encrypt-key", challenge)})
	res, err := conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: signedHeaders(body), Body: body})
	if err != nil {
		t.Fatalf("challenge: %v", err)
	}
	if !strings.Contains(string(res.Body), `"challenge":"ch-1"`) {
		t.Fatalf("challenge body: %s", res.Body)
	}
	// Invalid signature rejected.
	badHeaders := signedHeaders(body)
	badHeaders.Set("X-Lark-Signature", "deadbeef")
	if _, err := conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: badHeaders, Body: body}); im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}
	// Wrong verification token rejected.
	bad, _ := json.Marshal(map[string]string{"challenge": "ch", "token": "other"})
	badBody, _ := json.Marshal(map[string]string{"encrypt": mustEncrypt(t, "encrypt-key", bad)})
	if _, err := conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: signedHeaders(badBody), Body: badBody}); im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}
}

func mustEncrypt(t *testing.T, key string, plain []byte) string {
	t.Helper()
	enc, err := imcrypto.FeishuEncrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func TestFeishuMessageEvent(t *testing.T) {
	conn := &Connector{}
	cfg := testFeishuChannel("http://127.0.0.1:1")
	event := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "evt-1",
			"event_type": "im.message.receive_v1",
			"token":      "verify-token",
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id":   map[string]string{"open_id": "ou_1", "user_id": "u_1"},
				"sender_type": "user",
			},
			"message": map[string]any{
				"message_id":   "om_1",
				"chat_id":      "oc_1",
				"chat_type":    "group",
				"message_type": "text",
				"content":      `{"text":"@_user_1 部署一下"}`,
			},
		},
	}
	plain, _ := json.Marshal(event)
	body, _ := json.Marshal(map[string]string{"encrypt": mustEncrypt(t, "encrypt-key", plain)})
	res, err := conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: signedHeaders(body), Body: body})
	if err != nil {
		t.Fatalf("event: %v", err)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("messages = %d", len(res.Messages))
	}
	m := res.Messages[0]
	if m.ID != "om_1" || m.SenderID != "ou_1" || m.ChatID != "oc_1" || m.ChatType != "group" || m.Text != "@_user_1 部署一下" {
		t.Fatalf("unexpected message: %+v", m)
	}
	// Bot sender is ignored.
	event["event"].(map[string]any)["sender"].(map[string]any)["sender_type"] = "app"
	plain, _ = json.Marshal(event)
	body, _ = json.Marshal(map[string]string{"encrypt": mustEncrypt(t, "encrypt-key", plain)})
	res, err = conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: signedHeaders(body), Body: body})
	if err != nil || len(res.Messages) != 0 {
		t.Fatalf("bot message should be ignored: %v %+v", err, res.Messages)
	}
}

func TestFeishuSend(t *testing.T) {
	var tokenPath, msgPath, receiveType string
	var gotPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-123","expire":7200}`)
		case "/open-apis/im/v1/messages":
			tokenPath = r.Header.Get("Authorization")
			receiveType = r.URL.Query().Get("receive_id_type")
			msgPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&gotPayload)
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	conn := &Connector{}
	cfg := testFeishuChannel(server.URL)
	res, err := conn.Send(context.Background(), cfg, im.OutboundTarget{ID: "oc_1", Kind: "chat"}, im.OutboundMessage{Text: "回复内容"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if res.MessageID != "om_sent" || msgPath != "/open-apis/im/v1/messages" || tokenPath != "Bearer t-123" || receiveType != "chat_id" {
		t.Fatalf("send request wrong: %+v %s %s %s", res, msgPath, tokenPath, receiveType)
	}
	if gotPayload["receive_id"] != "oc_1" || gotPayload["msg_type"] != "text" {
		t.Fatalf("payload: %+v", gotPayload)
	}
}
