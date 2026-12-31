package dingtalk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
)

func testDingTalkChannel(webhook string) *im.ChannelConfig {
	return &im.ChannelConfig{
		ID:       "ding-talk",
		Platform: Platform,
		Credentials: map[string]string{
			"secret":     "ding-secret",
			"webhookUrl": webhook,
		},
	}
}

func TestDingTalkCallbackVerifyAndDecode(t *testing.T) {
	now := time.UnixMilli(1700000000000)
	conn := &Connector{now: func() time.Time { return now }}
	cfg := testDingTalkChannel("https://example.invalid/robot")
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	body, _ := json.Marshal(map[string]any{
		"msgtype":          "text",
		"msgId":            "ding-msg-1",
		"createAt":         1700000000000,
		"conversationType": "2",
		"conversationId":   "cid-1",
		"senderId":         "user-1",
		"senderNick":       "张三",
		"text":             map[string]string{"content": "@机器人 帮我查一下"},
		"atUsers":          []map[string]string{{"staffId": "staff-9"}},
	})
	header := http.Header{"Timestamp": {ts}, "Sign": {sign("ding-secret", ts)}}
	res, err := conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{Method: http.MethodPost, Header: header, Body: body})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if len(res.Messages) != 1 {
		t.Fatalf("messages = %d", len(res.Messages))
	}
	m := res.Messages[0]
	if m.ID != "ding-msg-1" || m.SenderID != "user-1" || m.ChatID != "cid-1" || m.ChatType != "group" || m.Text != "@机器人 帮我查一下" {
		t.Fatalf("unexpected message: %+v", m)
	}
	if len(m.Mentions) != 1 || m.Mentions[0] != "staff-9" {
		t.Fatalf("mentions: %+v", m.Mentions)
	}
	// Bad signature.
	_, err = conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Header: http.Header{"Timestamp": {ts}, "Sign": {"wrong"}},
		Body:   body,
	})
	if im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v", err)
	}
	// Stale timestamp.
	old := strconv.FormatInt(now.Add(-2*time.Hour).UnixMilli(), 10)
	_, err = conn.HandleCallback(context.Background(), cfg, im.CallbackRequest{
		Method: http.MethodPost,
		Header: http.Header{"Timestamp": {old}, "Sign": {sign("ding-secret", old)}},
		Body:   body,
	})
	if im.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("expected 401 for stale timestamp, got %v", err)
	}
}

func TestDingTalkWebhookSendSignsRequest(t *testing.T) {
	var got map[string]any
	var query url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer server.Close()
	conn := &Connector{}
	cfg := testDingTalkChannel(server.URL + "/robot/send?access_token=abc")
	if _, err := conn.Send(context.Background(), cfg, im.OutboundTarget{ID: "chat", Kind: "chat"}, im.OutboundMessage{Text: "通知"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	if got["msgtype"] != "text" {
		t.Fatalf("payload: %+v", got)
	}
	if query.Get("access_token") != "abc" || query.Get("timestamp") == "" || query.Get("sign") == "" {
		t.Fatalf("query: %v", query)
	}
	if query.Get("sign") != sign("ding-secret", query.Get("timestamp")) {
		t.Fatal("webhook sign mismatch")
	}
	// Platform error response surfaces as error.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"errcode":310000,"errmsg":"sign not match"}`)
	}))
	defer server2.Close()
	if _, err := conn.Send(context.Background(), testDingTalkChannel(server2.URL), im.OutboundTarget{ID: "x"}, im.OutboundMessage{Text: "x"}); err == nil || !strings.Contains(err.Error(), "310000") {
		t.Fatalf("expected errcode error, got %v", err)
	}
}
