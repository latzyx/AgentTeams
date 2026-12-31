// Package feishu implements the Feishu/Lark (飞书) event subscription
// callback connector and open-platform message sender.
package feishu

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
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
	if eventType != "" && eventType != "im.message.receive_v1" {
		// Non-message events are acknowledged. Known lightweight notifications
		// are normalized into a placeholder event message so routes can opt in.
		msg, ok := decodeFeishuEvent(eventType, outer.Event)
		if ok {
			msg.Platform = Platform
			result.Messages = []im.Message{msg}
		}
		return result, nil
	}
	var ev messageEvent
	if err := json.Unmarshal(outer.Event, &ev); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "飞书事件内容无效")
	}
	if ev.Type != "" && ev.Type != "im.message.receive_v1" {
		msg, ok := decodeFeishuEvent(ev.Type, outer.Event)
		if ok {
			msg.Platform = Platform
			result.Messages = []im.Message{msg}
		}
		return result, nil
	}
	if strings.EqualFold(ev.Sender.SenderType, "app") || strings.EqualFold(ev.Sender.SenderType, "bot") {
		return result, nil
	}
	senderID := ev.Sender.SenderID.OpenID
	if senderID == "" {
		senderID = ev.Sender.SenderID.UserID
	}
	if senderID == "" {
		senderID = ev.Sender.SenderID.UnionID
	}
	msg, ok := decodeFeishuMessage(ev, senderID, c.clock().Unix())
	if !ok {
		return result, nil
	}
	msg.Platform = Platform
	result.Messages = []im.Message{msg}
	return result, nil
}

// decodeFeishuMessage maps a Feishu/Lark message event to the unified model.
// Media/rich-text/card messages become readable placeholder text plus
// structured media metadata; unknown types degrade explicitly.
func decodeFeishuMessage(ev messageEvent, senderID string, now int64) (im.Message, bool) {
	m := ev.Message
	msg := im.Message{
		ID:        m.MessageID,
		SenderID:  senderID,
		ChatID:    m.ChatID,
		ChatType:  im.NormalizeChatType(m.ChatType),
		Timestamp: now,
	}
	for _, mention := range m.Mentions {
		id := mention.ID.OpenID
		if id == "" {
			id = mention.ID.UserID
		}
		if id != "" {
			msg.Mentions = append(msg.Mentions, id)
		}
	}
	content := strings.TrimSpace(m.Content)
	msgType := strings.ToLower(strings.TrimSpace(m.MessageType))
	parse := func(dst any) bool {
		if content == "" {
			return false
		}
		return json.Unmarshal([]byte(content), dst) == nil
	}
	switch msgType {
	case "", "text":
		var c struct {
			Text string `json:"text"`
		}
		if !parse(&c) || strings.TrimSpace(c.Text) == "" {
			return msg, false
		}
		msg.MsgType = im.MsgTypeText
		msg.Text = c.Text
	case "post":
		msg.MsgType = im.MsgTypeRichText
		text := parseFeishuPost(content)
		if text == "" {
			text = "[富文本]"
		}
		msg.Text = text
	case "image":
		var c struct {
			ImageKey string `json:"image_key"`
		}
		parse(&c)
		msg.MsgType = im.MsgTypeImage
		msg.Text = "[图片]"
		msg.Media = []im.MediaAttachment{{Type: "image", MediaID: c.ImageKey}}
	case "file":
		var c struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		parse(&c)
		msg.MsgType = im.MsgTypeFile
		name := strings.TrimSpace(c.FileName)
		if name == "" {
			name = "未命名文件"
		}
		msg.Text = "[文件] " + name
		msg.Media = []im.MediaAttachment{{Type: "file", MediaID: c.FileKey, Name: name}}
	case "audio":
		var c struct {
			FileKey  string `json:"file_key"`
			Duration int64  `json:"duration"`
		}
		parse(&c)
		msg.MsgType = im.MsgTypeVoice
		text := "[语音]"
		if c.Duration > 0 {
			text = fmt.Sprintf("[语音 %d 秒]", c.Duration/1000)
			if c.Duration < 1000 {
				text = "[语音]"
			}
		}
		msg.Text = text
		msg.Media = []im.MediaAttachment{{Type: "voice", MediaID: c.FileKey, Duration: c.Duration}}
	case "media":
		var c struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
			Duration int64  `json:"duration"`
		}
		parse(&c)
		msg.MsgType = im.MsgTypeVideo
		name := strings.TrimSpace(c.FileName)
		if name == "" {
			name = "视频"
		}
		msg.Text = "[视频] " + name
		msg.Media = []im.MediaAttachment{{Type: "video", MediaID: c.FileKey, Name: name, Duration: c.Duration}}
	case "sticker":
		var c struct {
			FileKey string `json:"file_key"`
		}
		parse(&c)
		msg.MsgType = im.MsgTypeImage
		msg.Text = "[表情]"
		msg.Media = []im.MediaAttachment{{Type: "sticker", MediaID: c.FileKey}}
	case "interactive":
		msg.MsgType = im.MsgTypeCard
		text := parseFeishuCard(content)
		if text == "" {
			text = "[卡片]"
		} else {
			text = "[卡片] " + text
		}
		msg.Text = text
	case "share_chat", "share_user":
		msg.MsgType = im.MsgTypeLink
		text := extractJSONStrings(content)
		if text == "" {
			text = "[分享]"
		} else {
			text = "[分享] " + text
		}
		msg.Text = text
	default:
		msg.MsgType = im.MsgTypeUnsupported
		rawType := strings.TrimSpace(m.MessageType)
		if rawType == "" {
			rawType = "unknown"
		}
		msg.Text = "[暂不支持的消息类型：" + rawType + "]"
	}
	return msg, strings.TrimSpace(msg.Text) != ""
}

func parseFeishuPost(content string) string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &root); err != nil {
		return ""
	}
	locale := "zh_cn"
	if _, ok := root[locale]; !ok {
		if _, ok := root["en_us"]; ok {
			locale = "en_us"
		} else {
			for k := range root {
				locale = k
				break
			}
		}
	}
	raw, ok := root[locale]
	if !ok {
		return ""
	}
	var body struct {
		Title   string `json:"title"`
		Content [][]struct {
			Tag      string `json:"tag"`
			Text     string `json:"text"`
			Href     string `json:"href"`
			UserName string `json:"user_name"`
			ImageKey string `json:"image_key"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ""
	}
	var parts []string
	if title := strings.TrimSpace(body.Title); title != "" {
		parts = append(parts, title)
	}
	for _, line := range body.Content {
		var lineParts []string
		for _, seg := range line {
			switch strings.ToLower(seg.Tag) {
			case "text":
				lineParts = append(lineParts, seg.Text)
			case "a":
				text := seg.Text
				if text == "" {
					text = seg.Href
				} else if seg.Href != "" && seg.Href != seg.Text {
					text = text + " (" + seg.Href + ")"
				}
				lineParts = append(lineParts, text)
			case "at":
				lineParts = append(lineParts, "@"+seg.UserName)
			case "img":
				lineParts = append(lineParts, "[图片]")
			case "media":
				lineParts = append(lineParts, "[视频]")
			case "emotion":
				lineParts = append(lineParts, "[表情]")
			}
		}
		if lineText := strings.TrimSpace(strings.Join(lineParts, " ")); lineText != "" {
			parts = append(parts, lineText)
		}
	}
	return strings.Join(parts, "\n")
}

func parseFeishuCard(content string) string {
	var card map[string]any
	if err := json.Unmarshal([]byte(content), &card); err != nil {
		return ""
	}
	var parts []string
	if title, ok := card["title"].(string); ok && strings.TrimSpace(title) != "" {
		parts = append(parts, strings.TrimSpace(title))
	}
	if header, ok := card["header"].(map[string]any); ok {
		if title, ok := header["title"].(map[string]any); ok {
			if content, ok := title["content"].(string); ok && strings.TrimSpace(content) != "" {
				parts = append(parts, strings.TrimSpace(content))
			}
		}
	}
	collectCardText(card, &parts)
	return strings.Join(parts, "\n")
}

func collectCardText(v any, parts *[]string) {
	switch t := v.(type) {
	case map[string]any:
		if text, ok := t["content"].(string); ok && strings.TrimSpace(text) != "" {
			*parts = append(*parts, strings.TrimSpace(text))
			return
		}
		if text, ok := t["text"].(string); ok && strings.TrimSpace(text) != "" {
			*parts = append(*parts, strings.TrimSpace(text))
			return
		}
		for k, child := range t {
			if k == "title" || k == "header" {
				continue
			}
			collectCardText(child, parts)
		}
	case []any:
		for _, child := range t {
			collectCardText(child, parts)
		}
	}
}

func extractJSONStrings(content string) string {
	var v any
	if err := json.Unmarshal([]byte(content), &v); err != nil {
		return ""
	}
	var parts []string
	collectStringValues(v, &parts)
	return strings.Join(parts, " ")
}

func collectStringValues(v any, parts *[]string) {
	switch t := v.(type) {
	case string:
		if strings.TrimSpace(t) != "" {
			*parts = append(*parts, strings.TrimSpace(t))
		}
	case map[string]any:
		for _, child := range t {
			collectStringValues(child, parts)
		}
	case []any:
		for _, child := range t {
			collectStringValues(child, parts)
		}
	}
}

// decodeFeishuEvent normalizes non-message events into a placeholder event
// message. Events without an identifiable sender/chat are acknowledged only.
func decodeFeishuEvent(eventType string, raw json.RawMessage) (im.Message, bool) {
	if strings.TrimSpace(eventType) == "" {
		return im.Message{}, false
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return im.Message{}, false
	}
	senderID := ""
	chatID := ""
	if op, ok := payload["operator"].(map[string]any); ok {
		senderID = firstString(op, "open_id", "user_id", "union_id")
	}
	if senderID == "" {
		if sender, ok := payload["sender"].(map[string]any); ok {
			if sid, ok := sender["sender_id"].(map[string]any); ok {
				senderID = firstString(sid, "open_id", "user_id", "union_id")
			}
		}
	}
	if chatID == "" {
		if chat, ok := payload["chat_id"].(string); ok {
			chatID = chat
		}
	}
	var parts []string
	parts = append(parts, "[事件] "+eventType)
	collectStringValues(payload, &parts)
	if senderID == "" {
		senderID = "event"
	}
	if chatID == "" {
		chatID = senderID
	}
	return im.Message{
		MsgType:   im.MsgTypeEvent,
		ID:        "event:" + eventType + ":" + senderID + ":" + chatID,
		SenderID:  senderID,
		ChatID:    chatID,
		ChatType:  "single",
		Text:      strings.Join(parts, " "),
		Timestamp: time.Now().Unix(),
	}, true
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

type tokenResponse struct {
	Code              int    `json:"code"`
	Msg               string `json:"msg"`
	TenantAccessToken string `json:"tenant_access_token"`
	Expire            int    `json:"expire"`
}

func (c *Connector) tokenCacheKey(cfg *im.ChannelConfig) string {
	return apiBase(cfg) + "|" + cred(cfg, "appId") + "|" + cred(cfg, "appSecret")
}

func (c *Connector) invalidateToken(cfg *im.ChannelConfig) {
	c.mu.Lock()
	delete(c.tokens, c.tokenCacheKey(cfg))
	c.mu.Unlock()
}

func (c *Connector) tenantToken(ctx context.Context, cfg *im.ChannelConfig) (string, error) {
	cacheKey := c.tokenCacheKey(cfg)
	c.mu.Lock()
	if c.tokens != nil {
		if entry, ok := c.tokens[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
			token := entry.token
			c.mu.Unlock()
			return token, nil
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
	msgType := "text"
	var content []byte
	format := strings.ToLower(strings.TrimSpace(msg.Format))
	switch format {
	case im.FormatMarkdown, im.FormatCard:
		msgType = "interactive"
		text := strings.TrimSpace(msg.Text)
		if format == im.FormatCard {
			text = im.DegradeMarkdown(text)
		}
		card := map[string]any{
			"config": map[string]any{"wide_screen_mode": true},
			"elements": []any{
				map[string]any{"tag": "markdown", "content": text},
			},
		}
		if title := strings.TrimSpace(msg.Title); title != "" {
			card["header"] = map[string]any{
				"title": map[string]any{"tag": "plain_text", "content": title},
			}
		}
		content, _ = json.Marshal(card)
	default:
		content, _ = json.Marshal(map[string]string{"text": im.OutboundText(msg)})
	}
	payload, _ := json.Marshal(map[string]any{
		"receive_id": target.ID,
		"msg_type":   msgType,
		"content":    string(content),
	})
	endpoint := apiBase(cfg) + "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(receiveType)
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.tenantToken(ctx, cfg)
		if err != nil {
			return im.SendResult{}, err
		}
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
			if attempt == 0 && isFeishuTokenError(resp.Code) {
				c.invalidateToken(cfg)
				continue
			}
			return im.SendResult{}, im.Errorf(http.StatusBadGateway, "飞书发送失败：%d %s", resp.Code, resp.Msg)
		}
		return im.SendResult{MessageID: resp.Data.MessageID}, nil
	}
	return im.SendResult{}, im.Errorf(http.StatusBadGateway, "飞书发送失败：令牌刷新后仍鉴权失败")
}

func isFeishuTokenError(code int) bool {
	switch code {
	case 99991661, 99991663, 99991664, 99991668:
		return true
	default:
		return false
	}
}

// MaxMessageBytes bounds outbound text chunking below Feishu's message size
// limit with headroom for JSON framing.
func (c *Connector) MaxMessageBytes(_ *im.ChannelConfig) int { return 30000 }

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
