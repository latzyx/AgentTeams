// Package feishu implements the Feishu/Lark (飞书) event subscription
// callback connector and open-platform message sender.
package feishu

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

const Platform = im.PlatformFeishu

func init() {
	im.Register(Platform, func() im.Connector { return &Connector{} })
}

// Connector implements im.Connector for Feishu/Lark.
type Connector struct {
	http *http.Client
	now  func() time.Time

	mu     sync.Mutex
	tokens map[string]tokenEntry
}

type tokenEntry struct {
	token     string
	expiresAt time.Time
}

func (c *Connector) client() *http.Client {
	if c.http == nil {
		c.http = &http.Client{Timeout: 10 * time.Second}
	}
	return c.http
}

func (c *Connector) Platform() string { return Platform }

func cred(cfg *im.ChannelConfig, key string) string {
	if cfg == nil || cfg.Credentials == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Credentials[key])
}

func apiBase(cfg *im.ChannelConfig) string {
	base := "https://open.feishu.cn"
	if cfg != nil && cfg.Options != nil {
		if v := strings.TrimSpace(cfg.Options["apiBase"]); v != "" {
			base = v
		}
	}
	return strings.TrimRight(base, "/")
}

func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	for _, key := range []string{"appId", "appSecret", "verificationToken"} {
		if cred(cfg, key) == "" {
			return im.Errorf(http.StatusBadRequest, "飞书通道缺少凭据 %s", key)
		}
	}
	return nil
}

type outerEnvelope struct {
	Encrypt   string          `json:"encrypt"`
	Challenge string          `json:"challenge"`
	Token     string          `json:"token"`
	Type      string          `json:"type"`
	Schema    string          `json:"schema"`
	Header    json.RawMessage `json:"header"`
	Event     json.RawMessage `json:"event"`
}

type eventHeader struct {
	EventID   string `json:"event_id"`
	EventType string `json:"event_type"`
	Token     string `json:"token"`
}

type messageEvent struct {
	Type   string `json:"type"`
	Sender struct {
		SenderID struct {
			OpenID  string `json:"open_id"`
			UserID  string `json:"user_id"`
			UnionID string `json:"union_id"`
		} `json:"sender_id"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Message struct {
		MessageID   string `json:"message_id"`
		ChatID      string `json:"chat_id"`
		ChatType    string `json:"chat_type"`
		MessageType string `json:"message_type"`
		Content     string `json:"content"`
		Mentions    []struct {
			ID struct {
				OpenID string `json:"open_id"`
				UserID string `json:"user_id"`
			} `json:"id"`
			Name string `json:"name"`
		} `json:"mentions"`
	} `json:"message"`
}

func (c *Connector) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Connector) HandleCallback(_ context.Context, cfg *im.ChannelConfig, req im.CallbackRequest) (*im.CallbackResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if req.Method != http.MethodPost {
		return nil, im.Errorf(http.StatusMethodNotAllowed, "飞书回调仅支持 POST")
	}
	encryptKey := cred(cfg, "encryptKey")
	rawBody := req.Body
	if encryptKey != "" {
		timestamp := strings.TrimSpace(req.Header.Get("X-Lark-Request-Timestamp"))
		nonce := strings.TrimSpace(req.Header.Get("X-Lark-Request-Nonce"))
		signature := strings.TrimSpace(req.Header.Get("X-Lark-Signature"))
		if timestamp == "" || nonce == "" || signature == "" {
			return nil, im.Errorf(http.StatusUnauthorized, "缺少飞书签名请求头")
		}
		if ts, err := time.Parse("2006-01-02T15:04:05Z", timestamp); err == nil {
			diff := c.clock().Sub(ts)
			if diff < 0 {
				diff = -diff
			}
			if diff > time.Hour {
				return nil, im.Errorf(http.StatusUnauthorized, "飞书回调时间戳超出允许范围")
			}
		}
		expected := imcrypto.FeishuSignature(timestamp, nonce, encryptKey, rawBody)
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(signature)), []byte(expected)) != 1 {
			return nil, im.Errorf(http.StatusUnauthorized, "飞书签名无效")
		}
	}

	var outer outerEnvelope
	if err := json.Unmarshal(rawBody, &outer); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "飞书回调报文格式无效")
	}
	payload := rawBody
	if strings.TrimSpace(outer.Encrypt) != "" {
		if encryptKey == "" {
			return nil, im.Errorf(http.StatusBadRequest, "飞书回调已加密但未配置 encryptKey")
		}
		decrypted, err := imcrypto.FeishuDecrypt(encryptKey, outer.Encrypt)
		if err != nil {
			return nil, im.Errorf(http.StatusUnauthorized, "飞书加密报文解密失败")
		}
		payload = decrypted
		if err := json.Unmarshal(payload, &outer); err != nil {
			return nil, im.Errorf(http.StatusBadRequest, "飞书解密报文格式无效")
		}
	}

	verificationToken := cred(cfg, "verificationToken")
	if outer.Challenge != "" {
		if outer.Token != "" && outer.Token != verificationToken {
			return nil, im.Errorf(http.StatusUnauthorized, "飞书 verificationToken 不匹配")
		}
		if outer.Token == "" {
			return nil, im.Errorf(http.StatusUnauthorized, "飞书 challenge 缺少 token")
		}
		body, _ := json.Marshal(map[string]string{"challenge": outer.Challenge})
		return &im.CallbackResult{Status: http.StatusOK, ContentType: "application/json", Body: body}, nil
	}

	eventType := ""
	token := outer.Token
	if len(outer.Header) > 0 {
		var h eventHeader
		if err := json.Unmarshal(outer.Header, &h); err == nil {
			if h.EventType != "" {
				eventType = h.EventType
			}
			if h.Token != "" {
				token = h.Token
			}
		}
	}
	result := &im.CallbackResult{Status: http.StatusOK, ContentType: "application/json", Body: []byte(`{}`)}
	if token != verificationToken {
		return nil, im.Errorf(http.StatusUnauthorized, "飞书 verificationToken 不匹配")
	}
	if len(outer.Event) == 0 {
		return result, nil
	}
	// Ignore non-message events (they are acknowledged with 200).
	if eventType != "" && eventType != "im.message.receive_v1" {
		return result, nil
	}
	var ev messageEvent
	if err := json.Unmarshal(outer.Event, &ev); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "飞书事件内容无效")
	}
	if ev.Type != "" && ev.Type != "im.message.receive_v1" {
		return result, nil
	}
	if strings.EqualFold(ev.Sender.SenderType, "app") || strings.EqualFold(ev.Sender.SenderType, "bot") {
		return result, nil
	}
	if ev.Message.MessageType != "" && ev.Message.MessageType != "text" {
		return result, nil
	}
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(ev.Message.Content), &content); err != nil || strings.TrimSpace(content.Text) == "" {
		return result, nil
	}
	senderID := ev.Sender.SenderID.OpenID
	if senderID == "" {
		senderID = ev.Sender.SenderID.UserID
	}
	if senderID == "" {
		senderID = ev.Sender.SenderID.UnionID
	}
	var mentions []string
	for _, m := range ev.Message.Mentions {
		id := m.ID.OpenID
		if id == "" {
			id = m.ID.UserID
		}
		if id != "" {
			mentions = append(mentions, id)
		}
	}
	result.Messages = []im.Message{{
		ID:        ev.Message.MessageID,
		SenderID:  senderID,
		ChatID:    ev.Message.ChatID,
		ChatType:  im.NormalizeChatType(ev.Message.ChatType),
		Text:      content.Text,
		Mentions:  mentions,
		Timestamp: c.clock().Unix(),
	}}
	return result, nil
}

type tokenResponse struct {
	Code              int    `json:"code"`
	Msg               string `json:"msg"`
	TenantAccessToken string `json:"tenant_access_token"`
	Expire            int    `json:"expire"`
}

func (c *Connector) tenantToken(ctx context.Context, cfg *im.ChannelConfig) (string, error) {
	cacheKey := apiBase(cfg) + "|" + cred(cfg, "appId") + "|" + cred(cfg, "appSecret")
	c.mu.Lock()
	if c.tokens != nil {
		if entry, ok := c.tokens[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
			c.mu.Unlock()
			return entry.token, nil
		}
	}
	c.mu.Unlock()

	payload, _ := json.Marshal(map[string]string{
		"app_id":     cred(cfg, "appId"),
		"app_secret": cred(cfg, "appSecret"),
	})
	body, err := c.doJSON(ctx, http.MethodPost, apiBase(cfg)+"/open-apis/auth/v3/tenant_access_token/internal", payload, "")
	if err != nil {
		return "", err
	}
	var resp tokenResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", im.Errorf(http.StatusBadGateway, "飞书 token 响应无效")
	}
	if resp.Code != 0 || resp.TenantAccessToken == "" {
		return "", im.Errorf(http.StatusBadGateway, "飞书获取 tenant_access_token 失败：%d %s", resp.Code, resp.Msg)
	}
	ttl := time.Duration(resp.Expire) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	if ttl > time.Minute {
		ttl -= time.Minute
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[string]tokenEntry{}
	}
	c.tokens[cacheKey] = tokenEntry{token: resp.TenantAccessToken, expiresAt: time.Now().Add(ttl)}
	c.mu.Unlock()
	return resp.TenantAccessToken, nil
}

func (c *Connector) Send(ctx context.Context, cfg *im.ChannelConfig, target im.OutboundTarget, msg im.OutboundMessage) (im.SendResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return im.SendResult{}, err
	}
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	if strings.TrimSpace(target.ID) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "目标 ID 不能为空")
	}
	receiveType := "chat_id"
	switch target.Kind {
	case "open_id", "user":
		receiveType = "open_id"
	case "user_id":
		receiveType = "user_id"
	case "union_id":
		receiveType = "union_id"
	case "chat", "chat_id", "":
		receiveType = "chat_id"
	default:
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "不支持的飞书目标类型：%s", target.Kind)
	}
	token, err := c.tenantToken(ctx, cfg)
	if err != nil {
		return im.SendResult{}, err
	}
	content, _ := json.Marshal(map[string]string{"text": msg.Text})
	payload, _ := json.Marshal(map[string]any{
		"receive_id": target.ID,
		"msg_type":   "text",
		"content":    string(content),
	})
	endpoint := apiBase(cfg) + "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(receiveType)
	body, err := c.doJSON(ctx, http.MethodPost, endpoint, payload, token)
	if err != nil {
		return im.SendResult{}, err
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "飞书发送响应无效")
	}
	if resp.Code != 0 {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "飞书发送失败：%d %s", resp.Code, resp.Msg)
	}
	return im.SendResult{MessageID: resp.Data.MessageID}, nil
}

func (c *Connector) doJSON(ctx context.Context, method, target string, payload []byte, bearer string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, im.Errorf(http.StatusBadGateway, "飞书请求失败：%v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, im.Errorf(http.StatusBadGateway, "读取飞书响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, im.Errorf(http.StatusBadGateway, "飞书返回 HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func (c *Connector) Health(_ context.Context, cfg *im.ChannelConfig) im.HealthStatus {
	status := im.HealthStatus{Platform: Platform, Configured: true}
	if err := c.ValidateConfig(cfg); err != nil {
		status.OK = false
		status.Message = err.Error()
		return status
	}
	status.OK = true
	status.Message = "配置有效（本地校验，未探测飞书 API 连通性）"
	return status
}

var _ im.Connector = (*Connector)(nil)
