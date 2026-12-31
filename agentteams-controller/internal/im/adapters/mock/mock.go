// Package mock implements an explicit local development/test connector. It
// performs no network calls and is only accepted by the service when
// AGENTTEAMS_IM_MOCK=1 is set.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
)

const Platform = im.PlatformMock

func init() {
	im.Register(Platform, func() im.Connector { return &Connector{} })
}

// SentMessage records one outbound mock send.
type SentMessage struct {
	Target map[string]string `json:"target"`
	Text   string            `json:"text"`
	Title  string            `json:"title,omitempty"`
	Format string            `json:"format,omitempty"`
	At     time.Time         `json:"at"`
}

// Connector implements im.Connector for local mock mode.
type Connector struct {
	mu   sync.Mutex
	sent []SentMessage
}

func (c *Connector) Platform() string { return Platform }

func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	if cfg == nil {
		return im.Errorf(http.StatusBadRequest, "通道配置不能为空")
	}
	return nil
}

type inboundPayload struct {
	Messages    []mockMessage        `json:"messages"`
	MessageID   string               `json:"messageId"`
	SenderID    string               `json:"senderId"`
	SenderName  string               `json:"senderName"`
	ChatID      string               `json:"chatId"`
	ChatType    string               `json:"chatType"`
	MsgType     string               `json:"msgType"`
	Text        string               `json:"text"`
	Media       []im.MediaAttachment `json:"media"`
	ReplyTarget string               `json:"replyTarget"`
	Timestamp   int64                `json:"timestamp"`
}

type mockMessage struct {
	MessageID   string                 `json:"messageId"`
	SenderID    string                 `json:"senderId"`
	SenderName  string                 `json:"senderName"`
	ChatID      string                 `json:"chatId"`
	ChatType    string                 `json:"chatType"`
	MsgType     string                 `json:"msgType"`
	Text        string                 `json:"text"`
	Media       []im.MediaAttachment   `json:"media"`
	ReplyTarget string                 `json:"replyTarget"`
	Timestamp   int64                  `json:"timestamp"`
}

func (c *Connector) HandleCallback(_ context.Context, cfg *im.ChannelConfig, req im.CallbackRequest) (*im.CallbackResult, error) {
	if req.Method == http.MethodGet {
		return &im.CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: []byte("mock-ok")}, nil
	}
	if token := strings.TrimSpace(cfg.Credentials["token"]); token != "" {
		got := strings.TrimSpace(req.Header.Get("X-Mock-Token"))
		if got == "" {
			got = req.Query.Get("token")
		}
		if got != token {
			return nil, im.Errorf(http.StatusUnauthorized, "mock 回调 token 无效")
		}
	}
	var payload inboundPayload
	if err := json.Unmarshal(req.Body, &payload); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "mock 回调报文格式无效")
	}
	list := payload.Messages
	if len(list) == 0 && (payload.Text != "" || payload.SenderID != "") {
		list = []mockMessage{{
			MessageID:   payload.MessageID,
			SenderID:    payload.SenderID,
			SenderName:  payload.SenderName,
			ChatID:      payload.ChatID,
			ChatType:    payload.ChatType,
			MsgType:     payload.MsgType,
			Text:        payload.Text,
			Media:       payload.Media,
			ReplyTarget: payload.ReplyTarget,
			Timestamp:   payload.Timestamp,
		}}
	}
	result := &im.CallbackResult{Status: http.StatusOK, ContentType: "application/json", Body: []byte(`{"ok":true}`)}
	for _, m := range list {
		chatID := m.ChatID
		if chatID == "" {
			chatID = m.SenderID
		}
		chatType := m.ChatType
		if chatType == "" {
			chatType = "single"
		}
		result.Messages = append(result.Messages, im.Message{
			ID:          m.MessageID,
			SenderID:    m.SenderID,
			SenderName:  m.SenderName,
			ChatID:      chatID,
			ChatType:    im.NormalizeChatType(chatType),
			MsgType:     m.MsgType,
			Text:        m.Text,
			Media:       m.Media,
			ReplyTarget: m.ReplyTarget,
			Timestamp:   m.Timestamp,
		})
	}
	return result, nil
}

func (c *Connector) Send(_ context.Context, _ *im.ChannelConfig, target im.OutboundTarget, msg im.OutboundMessage) (im.SendResult, error) {
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	c.mu.Lock()
	c.sent = append(c.sent, SentMessage{Target: map[string]string{"id": target.ID, "kind": target.Kind}, Text: msg.Text, Title: msg.Title, Format: msg.Format, At: time.Now().UTC()})
	count := len(c.sent)
	c.mu.Unlock()
	return im.SendResult{MessageID: fmt.Sprintf("mock-%d", count)}, nil
}

// MaxMessageBytes bounds mock outbound chunking.
func (c *Connector) MaxMessageBytes(_ *im.ChannelConfig) int { return 4096 }

// Sent returns a copy of all outbound mock sends (test helper).
func (c *Connector) Sent() []SentMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]SentMessage(nil), c.sent...)
}

func (c *Connector) Health(_ context.Context, _ *im.ChannelConfig) im.HealthStatus {
	return im.HealthStatus{Platform: Platform, Configured: true, OK: true, Message: "本地模拟通道（不连接真实平台）"}
}

var _ im.Connector = (*Connector)(nil)
