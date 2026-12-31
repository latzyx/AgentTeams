// Package dingtalk implements the DingTalk (钉钉) connector in two selectable
// modes:
//   - callback (default): outgoing robot callback receiver + signed custom-robot
//     webhook sender.
//   - stream: WebSocket long-connection mode (options.mode = "stream") using
//     the DingTalk Stream gateway with clientId/clientSecret credentials and
//     per-message sessionWebhook replies. Validation and message decoding are
//     shared with callback mode.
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

func option(cfg *im.ChannelConfig, key, def string) string {
	if cfg != nil && cfg.Options != nil {
		if v := strings.TrimSpace(cfg.Options[key]); v != "" {
			return v
		}
	}
	return def
}

func apiBase(cfg *im.ChannelConfig) string {
	return strings.TrimRight(option(cfg, "apiBase", "https://api.dingtalk.com"), "/")
}

// UsesLongConnection reports whether the channel is configured for Stream
// (WebSocket long-connection) mode via options.mode == "stream".
func (c *Connector) UsesLongConnection(cfg *im.ChannelConfig) bool {
	return strings.EqualFold(option(cfg, "mode", ""), "stream")
}

func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	if c.UsesLongConnection(cfg) {
		for _, key := range []string{"clientId", "clientSecret"} {
			if cred(cfg, key) == "" {
				return im.Errorf(http.StatusBadRequest, "钉钉 Stream 模式缺少凭据 %s", key)
			}
		}
		if webhook := cred(cfg, "webhookUrl"); webhook != "" {
			u, err := url.Parse(webhook)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return im.Errorf(http.StatusBadRequest, "钉钉 webhookUrl 不是合法的 HTTP(S) 地址")
			}
			if cred(cfg, "secret") == "" {
				return im.Errorf(http.StatusBadRequest, "钉钉配置 webhookUrl 时必须同时配置 secret")
			}
		}
		return nil
	}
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
	SenderStaff  string `json:"senderStaffId"`
	SenderNick   string `json:"senderNick"`
	ChatbotUser  string `json:"chatbotUserId"`
	SessionHook  string `json:"sessionWebhook"`
	Content      string `json:"content"`
	Text         struct {
		Content string `json:"content"`
	} `json:"text"`
	RichText struct {
		Content string `json:"content"`
	} `json:"richText"`
	FileName string `json:"fileName"`
	PicURL   string `json:"picUrl"`
	AtUsers  []struct {
		DingTalkID string `json:"dingtalkId"`
		StaffID    string `json:"staffId"`
	} `json:"atUsers"`
}

// decodeBotMessage converts DingTalk message payloads (callback and Stream
// mode share the bot message schema) to the unified model.
func decodeBotMessage(in callbackMessage) im.Message {
	msg := im.Message{
		ID:          in.MsgID,
		SenderID:    in.SenderID,
		SenderName:  in.SenderNick,
		ChatID:      in.ChatID,
		ChatType:    im.NormalizeChatType(in.Conversation),
		ReplyTarget: in.SessionHook,
		Timestamp:   in.CreateAt,
		Raw:         map[string]any{"chatbotUserId": in.ChatbotUser},
	}
	if msg.SenderID == "" {
		msg.SenderID = in.SenderStaff
	}
	for _, at := range in.AtUsers {
		id := at.StaffID
		if id == "" {
			id = at.DingTalkID
		}
		if id != "" {
			msg.Mentions = append(msg.Mentions, id)
		}
	}
	switch strings.ToLower(strings.TrimSpace(in.MsgType)) {
	case "", "text":
		msg.MsgType = im.MsgTypeText
		msg.Text = in.Text.Content
		if strings.TrimSpace(msg.Text) == "" {
			msg.Text = in.Content
		}
	case "richtext":
		msg.MsgType = im.MsgTypeRichText
		text := strings.TrimSpace(in.RichText.Content)
		if text == "" {
			text = strings.TrimSpace(in.Content)
		}
		if text == "" {
			text = "[富文本]"
		} else {
			text = "[富文本] " + text
		}
		msg.Text = text
	case "picture":
		msg.MsgType = im.MsgTypeImage
		msg.Text = "[图片]"
		msg.Media = []im.MediaAttachment{{Type: "image", URL: in.PicURL}}
	case "audio", "voice":
		msg.MsgType = im.MsgTypeVoice
		msg.Text = "[语音]"
	case "video":
		msg.MsgType = im.MsgTypeVideo
		msg.Text = "[视频]"
	case "file":
		msg.MsgType = im.MsgTypeFile
		name := strings.TrimSpace(in.FileName)
		if name == "" {
			name = "未命名文件"
		}
		msg.Text = "[文件] " + name
		msg.Media = []im.MediaAttachment{{Type: "file", Name: name}}
	case "markdown":
		msg.MsgType = im.MsgTypeRichText
		text := strings.TrimSpace(in.Content)
		if text == "" {
			text = strings.TrimSpace(in.Text.Content)
		}
		if text == "" {
			text = "[富文本]"
		}
		msg.Text = text
	case "actioncard", "interactive":
		msg.MsgType = im.MsgTypeCard
		text := strings.TrimSpace(in.Content)
		if text == "" {
			text = strings.TrimSpace(in.Text.Content)
		}
		if text == "" {
			text = "[卡片]"
		} else {
			text = "[卡片] " + text
		}
		msg.Text = text
	default:
		msg.MsgType = im.MsgTypeUnsupported
		rawType := strings.TrimSpace(in.MsgType)
		if rawType == "" {
			rawType = "unknown"
		}
		msg.Text = "[暂不支持的消息类型：" + rawType + "]"
	}
	return msg
}

func (c *Connector) HandleCallback(_ context.Context, cfg *im.ChannelConfig, req im.CallbackRequest) (*im.CallbackResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	if c.UsesLongConnection(cfg) {
		return nil, im.Errorf(http.StatusBadRequest, "钉钉通道为 Stream 模式，不接收 HTTP 回调")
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
	msg := decodeBotMessage(incoming)
	msg.Platform = im.PlatformDingTalk
	if strings.TrimSpace(msg.Text) == "" {
		return result, nil
	}
	result.Messages = []im.Message{msg}
	return result, nil
}

// buildSendPayload renders the outbound message for DingTalk webhooks (custom
// robot and sessionWebhook). Markdown/card formats are supported natively by
// DingTalk; cards degrade to markdown with a title heading.
func buildSendPayload(msg im.OutboundMessage, target im.OutboundTarget) map[string]any {
	format := strings.ToLower(strings.TrimSpace(msg.Format))
	payload := map[string]any{}
	switch format {
	case im.FormatMarkdown, im.FormatCard:
		title := strings.TrimSpace(msg.Title)
		if title == "" {
			title = "通知"
		}
		content := strings.TrimSpace(msg.Text)
		if format == im.FormatCard {
			content = im.DegradeMarkdown(content)
			content = "### " + title + "\n" + content
		}
		payload["msgtype"] = "markdown"
		payload["markdown"] = map[string]any{"title": title, "text": content}
	default:
		payload["msgtype"] = "text"
		payload["text"] = map[string]any{"content": im.OutboundText(msg)}
	}
	if strings.TrimSpace(target.ID) != "" && target.Kind == "at" {
		payload["at"] = map[string]any{"atMobiles": []string{target.ID}}
	}
	return payload
}

func (c *Connector) sendPayload(ctx context.Context, endpoint string, payload map[string]any) error {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return im.Errorf(http.StatusBadRequest, "钉钉请求地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return im.Errorf(http.StatusBadGateway, "钉钉请求失败：%v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return im.Errorf(http.StatusBadGateway, "钉钉返回 HTTP %d", resp.StatusCode)
	}
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return im.Errorf(http.StatusBadGateway, "钉钉响应格式无效")
	}
	if result.ErrCode != 0 {
		return im.Errorf(http.StatusBadGateway, "钉钉发送失败：%d %s", result.ErrCode, result.ErrMsg)
	}
	return nil
}

func (c *Connector) Send(ctx context.Context, cfg *im.ChannelConfig, target im.OutboundTarget, msg im.OutboundMessage) (im.SendResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return im.SendResult{}, err
	}
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	if target.Kind == "reply" || target.Kind == "session_webhook" {
		if strings.TrimSpace(target.ID) == "" {
			return im.SendResult{}, im.Errorf(http.StatusBadRequest, "会话回复地址不能为空")
		}
		u, err := url.Parse(target.ID)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return im.SendResult{}, im.Errorf(http.StatusBadRequest, "钉钉会话回复地址无效")
		}
		if err := c.sendPayload(ctx, target.ID, buildSendPayload(msg, target)); err != nil {
			return im.SendResult{}, err
		}
		return im.SendResult{}, nil
	}
	if c.UsesLongConnection(cfg) && cred(cfg, "webhookUrl") == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "钉钉 Stream 模式主动发送需要配置 webhookUrl，或使用会话回复地址")
	}
	webhookURL := cred(cfg, "webhookUrl")
	if webhookURL == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "钉钉通道缺少凭据 webhookUrl（机器人 webhook 地址）")
	}
	u, err := url.Parse(webhookURL)
	if err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "钉钉 webhookUrl 无效")
	}
	ts := strconv.FormatInt(c.clock().UnixMilli(), 10)
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign(cred(cfg, "secret"), ts))
	u.RawQuery = q.Encode()
	if err := c.sendPayload(ctx, u.String(), buildSendPayload(msg, target)); err != nil {
		return im.SendResult{}, err
	}
	return im.SendResult{}, nil
}

// MaxMessageBytes bounds outbound text chunks below DingTalk's message size
// limit with headroom for JSON framing.
func (c *Connector) MaxMessageBytes(_ *im.ChannelConfig) int { return 18000 }

func (c *Connector) Health(_ context.Context, cfg *im.ChannelConfig) im.HealthStatus {
	status := im.HealthStatus{Platform: Platform, Configured: true}
	if c.UsesLongConnection(cfg) {
		status.Mode = "stream"
	}
	if err := c.ValidateConfig(cfg); err != nil {
		status.OK = false
		status.Message = err.Error()
		return status
	}
	status.OK = true
	if status.Mode == "stream" {
		status.Message = "配置有效（Stream 长连接模式，本地校验，未探测钉钉网关连通性）"
	} else {
		status.Message = "配置有效（本地校验，未探测钉钉 API 连通性）"
	}
	return status
}

var _ im.Connector = (*Connector)(nil)
var _ im.LongConnector = (*Connector)(nil)
var _ im.LongConnectionMode = (*Connector)(nil)
var _ im.MessageLimiter = (*Connector)(nil)
