package wecom

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

func testChannel(t *testing.T, apiBase string) (*ChannelConfig, []byte) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	aesKey := base64.StdEncoding.EncodeToString(key)[:43]
	cfg := &im.ChannelConfig{
		ID:       "wecom-test",
		Platform: Platform,
		Options:  map[string]string{"apiBase": apiBase},
		Credentials: map[string]string{
			"corpId":         "corp-1",
			"agentId":        "1000002",
			"secret":         "app-secret",
			"token":          "callback-token",
			"encodingAesKey": aesKey,
		},
	}
	return cfg, key
}

// alias keeps test helpers readable.
type ChannelConfig = im.ChannelConfig

func TestWeComURLVerification(t *testing.T) {
	cfg, key := testChannel(t, "http://127.0.0.1:1")
	enc, err := imcrypto.EncryptAESPayload(key, []byte("echo-123"), "corp-1")
	if err != nil {
		t.Fatal(err)
	}
	ts, nonce := "1700000000", "n1"
	sig := imcrypto.SHA1Signature("callback-token", ts, nonce, enc)
	res, err := (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodGet,
		Query:  url.Values{"msg_signature": {sig}, "timestamp": {ts}, "nonce": {nonce}, "echostr": {enc}},
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if string(res.Body) != "echo-123" {
		t.Fatalf("echo body = %q", res.Body)
	}
	// Wrong signature is rejected.
	_, err = (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodGet,
		Query:  url.Values{"msg_signature": {"bad"}, "timestamp": {ts}, "nonce": {nonce}, "echostr": {enc}},
	})
	if im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}
}

func TestWeComEncryptedMessageDecode(t *testing.T) {
	cfg, key := testChannel(t, "http://127.0.0.1:1")
	inner := `<xml><ToUserName>corp-1</ToUserName><FromUserName>zhangsan</FromUserName><CreateTime>1700000001</CreateTime><MsgType>text</MsgType><Content>你好 机器人</Content><MsgId>msg-1</MsgId><AgentID>1000002</AgentID></xml>`
	enc, err := imcrypto.EncryptAESPayload(key, []byte(inner), "corp-1")
	if err != nil {
		t.Fatal(err)
	}
	ts, nonce := "1700000000", "n2"
	sig := imcrypto.SHA1Signature("callback-token", ts, nonce, enc)
	body := []byte(`<xml><ToUserName>corp-1</ToUserName><Encrypt><![CDATA[` + enc + `]]></Encrypt><AgentID>1000002</AgentID></xml>`)
	res, err := (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Query:  url.Values{"msg_signature": {sig}, "timestamp": {ts}, "nonce": {nonce}},
		Body:   body,
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("messages = %d", len(res.Messages))
	}
	m := res.Messages[0]
	if m.ID != "msg-1" || m.SenderID != "zhangsan" || m.Text != "你好 机器人" || m.ChatType != "single" {
		t.Fatalf("unexpected message: %+v", m)
	}
	// Tampered ciphertext fails signature.
	_, err = (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Query:  url.Values{"msg_signature": {sig}, "timestamp": {ts}, "nonce": {nonce}},
		Body:   []byte(`<xml><Encrypt>xxxx</Encrypt></xml>`),
	})
	if im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}
}

func TestWeComSendAppAndChat(t *testing.T) {
	var sentPath string
	var sentPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			if r.URL.Query().Get("corpid") != "corp-1" || r.URL.Query().Get("corpsecret") != "app-secret" {
				t.Errorf("bad gettoken query: %s", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok","access_token":"tok-1","expires_in":7200}`)
		case "/cgi-bin/message/send", "/cgi-bin/appchat/send":
			sentPath = r.URL.Path
			if r.URL.Query().Get("access_token") != "tok-1" {
				t.Errorf("bad access token: %s", r.URL.RawQuery)
			}
			_ = json.NewDecoder(r.Body).Decode(&sentPayload)
			_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg, _ := testChannel(t, server.URL)
	conn := &Connector{}
	if _, err := conn.Send(context.Background(), cfg, im.OutboundTarget{ID: "zhangsan"}, im.OutboundMessage{Text: "hi"}); err != nil {
		t.Fatalf("send app: %v", err)
	}
	if sentPath != "/cgi-bin/message/send" || sentPayload["touser"] != "zhangsan" || sentPayload["agentid"].(float64) != 1000002 {
		t.Fatalf("unexpected payload %s %+v", sentPath, sentPayload)
	}
	if _, err := conn.Send(context.Background(), cfg, im.OutboundTarget{ID: "chat-9", Kind: "chat"}, im.OutboundMessage{Text: "hi group"}); err != nil {
		t.Fatalf("send chat: %v", err)
	}
	if sentPath != "/cgi-bin/appchat/send" || sentPayload["chatid"] != "chat-9" {
		t.Fatalf("unexpected chat payload %s %+v", sentPath, sentPayload)
	}
}

func TestWeComWebhookSendAndValidation(t *testing.T) {
	var gotContent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotContent = body.Text.Content
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer server.Close()
	cfg := &im.ChannelConfig{
		ID:       "wecom-hook",
		Platform: Platform,
		Credentials: map[string]string{
			"corpId":         "corp-1",
			"token":          "t",
			"encodingAesKey": strings.Repeat("A", 43),
			"webhookUrl":     server.URL + "/robot/send?key=abc",
		},
	}
	// strings.Repeat("A",43) is a valid 43-char base64 key.
	if _, err := (&Connector{}).Send(context.Background(), cfg, im.OutboundTarget{ID: "robot", Kind: "robot"}, im.OutboundMessage{Text: "notify"}); err != nil {
		t.Fatalf("webhook send: %v", err)
	}
	if gotContent != "notify" {
		t.Fatalf("webhook content = %q", gotContent)
	}
	bad := &im.ChannelConfig{ID: "bad", Platform: Platform, Credentials: map[string]string{"token": "t"}}
	if err := (&Connector{}).ValidateConfig(bad); err == nil {
		t.Fatal("expected validation error")
	}
}
