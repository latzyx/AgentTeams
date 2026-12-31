package wechatofficial

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

func testWeChatChannel(t *testing.T, apiBase string) (*im.ChannelConfig, []byte) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	aesKey := base64.StdEncoding.EncodeToString(key)[:43]
	return &im.ChannelConfig{
		ID:       "wechat-test",
		Platform: Platform,
		Options:  map[string]string{"apiBase": apiBase},
		Credentials: map[string]string{
			"appId":          "wx-app-1",
			"appSecret":      "wx-secret",
			"token":          "wx-token",
			"encodingAesKey": aesKey,
		},
	}, key
}

func TestWeChatOfficialVerifyAndDecode(t *testing.T) {
	cfg, key := testWeChatChannel(t, "http://127.0.0.1:1")
	ts, nonce := "1700000000", "n1"
	sig := imcrypto.SHA1Signature("wx-token", ts, nonce)
	res, err := (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodGet,
		Query:  url.Values{"signature": {sig}, "timestamp": {ts}, "nonce": {nonce}, "echostr": {"echo-wx"}},
	})
	if err != nil || res == nil || string(res.Body) != "echo-wx" {
		t.Fatalf("GET verify: %v %+v", err, res)
	}
	if _, err := (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodGet,
		Query:  url.Values{"signature": {"bad"}, "timestamp": {ts}, "nonce": {nonce}, "echostr": {"x"}},
	}); im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}

	inner := `<xml><ToUserName>gh_account</ToUserName><FromUserName>openid-1</FromUserName><CreateTime>1700000001</CreateTime><MsgType>text</MsgType><Content>查询进度</Content><MsgId>wx-msg-1</MsgId></xml>`
	enc, err := imcrypto.EncryptAESPayload(key, []byte(inner), "wx-app-1")
	if err != nil {
		t.Fatal(err)
	}
	msgSig := imcrypto.SHA1Signature("wx-token", ts, nonce, enc)
	body := []byte(`<xml><ToUserName>gh_account</ToUserName><Encrypt><![CDATA[` + enc + `]]></Encrypt></xml>`)
	res, err = (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Query:  url.Values{"signature": {sig}, "timestamp": {ts}, "nonce": {nonce}, "msg_signature": {msgSig}},
		Body:   body,
	})
	if err != nil {
		t.Fatalf("POST decode: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].SenderID != "openid-1" || res.Messages[0].Text != "查询进度" || res.Messages[0].ID != "wx-msg-1" {
		t.Fatalf("unexpected messages: %+v", res.Messages)
	}
	if string(res.Body) != "success" {
		t.Fatalf("response body = %q", res.Body)
	}
}

func TestWeChatOfficialPlaintextAndSend(t *testing.T) {
	cfg, _ := testWeChatChannel(t, "http://127.0.0.1:1")
	delete(cfg.Credentials, "encodingAesKey")
	ts, nonce := "1700000000", "n2"
	sig := imcrypto.SHA1Signature("wx-token", ts, nonce)
	plain := []byte(`<xml><FromUserName>openid-2</FromUserName><MsgType>text</MsgType><Content>你好</Content><MsgId>m2</MsgId></xml>`)
	res, err := (&Connector{}).HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Query:  url.Values{"signature": {sig}, "timestamp": {ts}, "nonce": {nonce}},
		Body:   plain,
	})
	if err != nil || len(res.Messages) != 1 || res.Messages[0].Text != "你好" {
		t.Fatalf("plaintext decode: %v %+v", err, res)
	}

	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/token":
			_, _ = io.WriteString(w, `{"access_token":"wx-tok","expires_in":7200}`)
		case "/cgi-bin/message/custom/send":
			if r.URL.Query().Get("access_token") != "wx-tok" {
				t.Errorf("bad token: %s", r.URL.RawQuery)
			}
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg.Options = map[string]string{"apiBase": server.URL}
	if _, err := (&Connector{}).Send(context.Background(), cfg, im.OutboundTarget{ID: "openid-2"}, im.OutboundMessage{Text: "回复"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if got["touser"] != "openid-2" || got["msgtype"] != "text" {
		t.Fatalf("payload: %+v", got)
	}
}
