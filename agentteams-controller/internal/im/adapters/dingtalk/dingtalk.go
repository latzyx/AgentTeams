// Package dingtalk implements the DingTalk (钉钉) outgoing robot callback
// connector and signed custom-robot webhook sender.
//
// DingTalk Stream mode (WebSocket long connection) is intentionally not
// implemented; deployments use the outgoing robot callback instead. The
// im.LongConnector interface leaves room for a future Stream adapter.
package dingtalk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
)

const Platform = im.PlatformDingTalk

func init() {
	im.Register(Platform, func() im.Connector { return &Connector{} })
}

// Connector implements im.Connector for DingTalk.
type Connector struct {
	http *http.Client
	now  func() time.Time
	// maxSkew bounds the callback timestamp freshness window.
	maxSkew time.Duration
}

func (c *Connector) client() *http.Client {
	if c.http == nil {
		c.http = &http.Client{Timeout: 10 * time.Second}
	}
	return c.http
}

func (c *Connector) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Connector) skew() time.Duration {
	if c.maxSkew > 0 {
		return c.maxSkew
	}
	return time.Hour
}

func (c *Connector) Platform() string { return Platform }

func cred(cfg *im.ChannelConfig, key string) string {
	if cfg == nil || cfg.Credentials == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Credentials[key])
}

func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	if cred(cfg, "secret") == "" {
		return im.Errorf(http.StatusBadRequest, "钉钉通道缺少凭据 secret（机器人加签密钥）")
	}
	if cred(cfg, "webhookUrl") == "" {
		return im.Errorf(http.StatusBadRequest, "钉钉通道缺少凭据 webhookUrl（机器人 webhook 地址）")
	}
	u, err := url.Parse(cred(cfg, "webhookUrl"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return im.Errorf(http.StatusBadRequest, "钉钉 webhookUrl 不是合法的 HTTP(S) 地址")
	}
	return nil
}

// sign computes Base64(HMAC-SHA256(secret, timestamp + "\n" + secret)).
func sign(secret, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, timestamp+"\n"+secret)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type callbackMessage struct {
	MsgType      string `json:"msgtype"`
	MsgID        string `json:"msgId"`
	CreateAt     int64  `json:"createAt"`
	Conversation string `json:"conversationType"`
	ChatID       string `json:"conversationId"`
	SenderID     string `json:"senderId"`
	SenderNick   string `json:"senderNick"`
	ChatbotUser  string `json:"chatbotUserId"`
	Text         struct {
		Content string `json:"content"`
	} `json:"text"`
	AtUsers []struct {
		DingTalkID string `json:"dingtalkId"`
		StaffID    string `json:"staffId"`
	} `json:"atUsers"`
}

func (c *Connector) HandleCallback(_ context.Context, cfg *im.ChannelConfig, req im.CallbackRequest) (*im.CallbackResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if req.Method != http.MethodPost {
		return nil, im.Errorf(http.StatusMethodNotAllowed, "钉钉回调仅支持 POST")
	}
	timestamp := strings.TrimSpace(req.Header.Get("timestamp"))
	if timestamp == "" {
		timestamp = strings.TrimSpace(req.Query.Get("timestamp"))
	}
	signature := strings.TrimSpace(req.Header.Get("sign"))
	if signature == "" {
		signature = strings.TrimSpace(req.Query.Get("sign"))
	}
	if timestamp == "" || signature == "" {
		return nil, im.Errorf(http.StatusUnauthorized, "缺少钉钉签名请求头")
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return nil, im.Errorf(http.StatusUnauthorized, "钉钉 timestamp 无效")
	}
	// DingTalk timestamps are milliseconds.
	callbackTime := time.UnixMilli(ts)
	diff := c.clock().Sub(callbackTime)
	if diff < 0 {
		diff = -diff
	}
	if diff > c.skew() {
		return nil, im.Errorf(http.StatusUnauthorized, "钉钉回调时间戳超出允许范围")
	}
	expected := sign(cred(cfg, "secret"), timestamp)
	if !hmac.Equal([]byte(signature), []byte(expected)) {
		return nil, im.Errorf(http.StatusUnauthorized, "钉钉签名无效")
	}
	var incoming callbackMessage
	if err := json.Unmarshal(req.Body, &incoming); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "钉钉回调报文格式无效")
	}
	result := &im.CallbackResult{
		Status:      http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{}`),
	}
	if !strings.EqualFold(incoming.MsgType, "text") || strings.TrimSpace(incoming.Text.Content) == "" {
		return result, nil
	}
	var mentions []string
	for _, at := range incoming.AtUsers {
		id := at.StaffID
		if id == "" {
			id = at.DingTalkID
		}
		if id != "" {
			mentions = append(mentions, id)
		}
	}
	result.Messages = []im.Message{{
		ID:         incoming.MsgID,
		SenderID:   incoming.SenderID,
		SenderName: incoming.SenderNick,
		ChatID:     incoming.ChatID,
		ChatType:   im.NormalizeChatType(incoming.Conversation),
		Text:       incoming.Text.Content,
		Mentions:   mentions,
		Timestamp:  incoming.CreateAt,
		Raw:        map[string]any{"chatbotUserId": incoming.ChatbotUser},
	}}
	return result, nil
}

func (c *Connector) Send(ctx context.Context, cfg *im.ChannelConfig, target im.OutboundTarget, msg im.OutboundMessage) (im.SendResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return im.SendResult{}, err
	}
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	webhookURL := cred(cfg, "webhookUrl")
	u, err := url.Parse(webhookURL)
	if err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "钉钉 webhookUrl 无效")
	}
	ts := strconv.FormatInt(c.clock().UnixMilli(), 10)
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign(cred(cfg, "secret"), ts))
	u.RawQuery = q.Encode()

	payload := map[string]any{
		"msgtype": "text",
		"text":    map[string]any{"content": msg.Text},
	}
	if strings.TrimSpace(target.ID) != "" && target.Kind == "at" {
		payload["at"] = map[string]any{"atMobiles": []string{target.ID}}
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return im.SendResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "钉钉请求失败：%v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "钉钉返回 HTTP %d", resp.StatusCode)
	}
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "钉钉响应格式无效")
	}
	if result.ErrCode != 0 {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "钉钉发送失败：%d %s", result.ErrCode, result.ErrMsg)
	}
	return im.SendResult{}, nil
}

func (c *Connector) Health(_ context.Context, cfg *im.ChannelConfig) im.HealthStatus {
	status := im.HealthStatus{Platform: Platform, Configured: true}
	if err := c.ValidateConfig(cfg); err != nil {
		status.OK = false
		status.Message = err.Error()
		return status
	}
	status.OK = true
	status.Message = "配置有效（本地校验，未探测钉钉 API 连通性）"
	return status
}

var _ im.Connector = (*Connector)(nil)
