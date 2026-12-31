// Package wechatofficial implements the WeChat Official Account (微信公众号 /
// 微信客服回调) connector: GET signature verification, encrypted/plain XML
// message decoding, and customer-service text replies.
//
// Personal WeChat (个人微信) has no official individual API; this adapter
// intentionally does not use unofficial hooks or reverse-engineered protocols.
package wechatofficial

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

const Platform = im.PlatformWeChatOfficial

func init() {
	im.Register(Platform, func() im.Connector { return &Connector{} })
}

// Connector implements im.Connector for WeChat Official Account.
type Connector struct {
	http *http.Client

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
	base := "https://api.weixin.qq.com"
	if cfg != nil && cfg.Options != nil {
		if v := strings.TrimSpace(cfg.Options["apiBase"]); v != "" {
			base = v
		}
	}
	return strings.TrimRight(base, "/")
}

func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	for _, key := range []string{"appId", "appSecret", "token"} {
		if cred(cfg, key) == "" {
			return im.Errorf(http.StatusBadRequest, "微信公众号通道缺少凭据 %s", key)
		}
	}
	if key := cred(cfg, "encodingAesKey"); key != "" {
		if _, err := imcrypto.AESKeyFromEncodingAESKey(key); err != nil {
			return im.Errorf(http.StatusBadRequest, "微信公众号 EncodingAESKey 无效：%v", err)
		}
	}
	return nil
}

type xmlMessage struct {
	XMLName     xml.Name `xml:"xml"`
	ToUserName  string   `xml:"ToUserName"`
	FromUser    string   `xml:"FromUserName"`
	CreateTime  int64    `xml:"CreateTime"`
	MsgType     string   `xml:"MsgType"`
	Content     string   `xml:"Content"`
	MsgID       string   `xml:"MsgId"`
	Encrypt     string   `xml:"Encrypt"`
	PicURL      string   `xml:"PicUrl"`
	MediaID     string   `xml:"MediaId"`
	Format      string   `xml:"Format"`
	Recognition string   `xml:"Recognition"`
	Title       string   `xml:"Title"`
	Description string   `xml:"Description"`
	URL         string   `xml:"Url"`
	LocationX   string   `xml:"Location_X"`
	LocationY   string   `xml:"Location_Y"`
	Label       string   `xml:"Label"`
	Event       string   `xml:"Event"`
	EventKey    string   `xml:"EventKey"`
}

func decodeMessage(m xmlMessage) im.Message {
	msg := im.Message{
		ID:        m.MsgID,
		SenderID:  m.FromUser,
		ChatID:    m.FromUser,
		ChatType:  "single",
		Timestamp: m.CreateTime,
		Raw:       map[string]any{"toUser": m.ToUserName},
	}
	switch strings.ToLower(strings.TrimSpace(m.MsgType)) {
	case "text":
		msg.MsgType = im.MsgTypeText
		msg.Text = m.Content
	case "image":
		msg.MsgType = im.MsgTypeImage
		msg.Text = "[图片]"
		msg.Media = []im.MediaAttachment{{Type: "image", URL: m.PicURL, MediaID: m.MediaID}}
	case "voice":
		msg.MsgType = im.MsgTypeVoice
		msg.Text = "[语音]"
		if r := strings.TrimSpace(m.Recognition); r != "" {
			msg.Text = "[语音] " + r
		}
		msg.Media = []im.MediaAttachment{{Type: "voice", MediaID: m.MediaID, MimeType: m.Format}}
	case "video", "shortvideo":
		msg.MsgType = im.MsgTypeVideo
		msg.Text = "[视频]"
		msg.Media = []im.MediaAttachment{{Type: "video", MediaID: m.MediaID, MimeType: m.Format}}
	case "location":
		msg.MsgType = im.MsgTypeLocation
		label := strings.TrimSpace(m.Label)
		if label == "" {
			label = "位置"
		}
		msg.Text = "[位置] " + label + " (" + m.LocationX + "," + m.LocationY + ")"
	case "link":
		msg.MsgType = im.MsgTypeLink
		msg.Text = strings.TrimSpace("[链接] " + m.Title + " " + m.URL)
	case "event":
		msg.MsgType = im.MsgTypeEvent
		ev := strings.TrimSpace(m.Event)
		if ev == "" {
			ev = "unknown"
		}
		text := "[事件] " + ev
		if key := strings.TrimSpace(m.EventKey); key != "" {
			text += " " + key
		}
		msg.Text = text
	default:
		msg.MsgType = im.MsgTypeUnsupported
		rawType := strings.TrimSpace(m.MsgType)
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
	token := cred(cfg, "token")
	timestamp := req.Query.Get("timestamp")
	nonce := req.Query.Get("nonce")
	if timestamp == "" || nonce == "" {
		return nil, im.Errorf(http.StatusBadRequest, "缺少微信签名参数 timestamp/nonce")
	}
	if req.Method == http.MethodGet {
		signature := req.Query.Get("signature")
		echo := req.Query.Get("echostr")
		if signature == "" || echo == "" {
			return nil, im.Errorf(http.StatusBadRequest, "缺少 signature 或 echostr")
		}
		if !imcrypto.SHA1SignatureEqual(signature, token, timestamp, nonce) {
			return nil, im.Errorf(http.StatusUnauthorized, "微信公众号 URL 验证签名无效")
		}
		return &im.CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: []byte(echo)}, nil
	}

	// POST: plaintext or safe (encrypted) mode.
	var outer xmlMessage
	if err := xml.Unmarshal(req.Body, &outer); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "微信公众号回调报文格式无效")
	}
	plain := req.Body
	if strings.TrimSpace(outer.Encrypt) != "" {
		msgSignature := req.Query.Get("msg_signature")
		if msgSignature == "" {
			return nil, im.Errorf(http.StatusBadRequest, "缺少 msg_signature")
		}
		if !imcrypto.SHA1SignatureEqual(msgSignature, token, timestamp, nonce, outer.Encrypt) {
			return nil, im.Errorf(http.StatusUnauthorized, "微信公众号消息签名无效")
		}
		keyRaw := cred(cfg, "encodingAesKey")
		if keyRaw == "" {
			return nil, im.Errorf(http.StatusBadRequest, "微信公众号加密消息需要配置 encodingAesKey")
		}
		key, err := imcrypto.AESKeyFromEncodingAESKey(keyRaw)
		if err != nil {
			return nil, im.Errorf(http.StatusBadRequest, "%v", err)
		}
		decrypted, receiveID, err := imcrypto.DecryptAESPayload(key, outer.Encrypt)
		if err != nil {
			return nil, im.Errorf(http.StatusUnauthorized, "微信公众号消息解密失败")
		}
		if appID := cred(cfg, "appId"); receiveID != "" && receiveID != appID {
			return nil, im.Errorf(http.StatusUnauthorized, "微信公众号消息接收方不匹配")
		}
		plain = decrypted
	} else {
		if signature := req.Query.Get("signature"); signature != "" {
			if !imcrypto.SHA1SignatureEqual(signature, token, timestamp, nonce) {
				return nil, im.Errorf(http.StatusUnauthorized, "微信公众号消息签名无效")
			}
		} else if cred(cfg, "encodingAesKey") != "" {
			return nil, im.Errorf(http.StatusUnauthorized, "微信公众号安全模式缺少 msg_signature")
		}
	}

	var msgXML xmlMessage
	if err := xml.Unmarshal(plain, &msgXML); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "微信公众号消息 XML 解析失败")
	}
	result := &im.CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: []byte("success")}
	msg := decodeMessage(msgXML)
	if strings.TrimSpace(msg.Text) == "" {
		return result, nil
	}
	result.Messages = []im.Message{msg}
	return result, nil
}

type tokenResponse struct {
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

func (c *Connector) tokenCacheKey(cfg *im.ChannelConfig) string {
	return apiBase(cfg) + "|" + cred(cfg, "appId") + "|" + cred(cfg, "appSecret")
}

func (c *Connector) invalidateToken(cfg *im.ChannelConfig) {
	c.mu.Lock()
	delete(c.tokens, c.tokenCacheKey(cfg))
	c.mu.Unlock()
}

func (c *Connector) accessToken(ctx context.Context, cfg *im.ChannelConfig) (string, error) {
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

	u := apiBase(cfg) + "/cgi-bin/token?grant_type=client_credential&appid=" +
		url.QueryEscape(cred(cfg, "appId")) + "&secret=" + url.QueryEscape(cred(cfg, "appSecret"))
	body, err := c.doGet(ctx, u)
	if err != nil {
		return "", err
	}
	var resp tokenResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", im.Errorf(http.StatusBadGateway, "微信公众号 token 响应无效")
	}
	if resp.AccessToken == "" {
		return "", im.Errorf(http.StatusBadGateway, "微信公众号获取 access_token 失败：%d %s", resp.ErrCode, resp.ErrMsg)
	}
	ttl := time.Duration(resp.ExpiresIn) * time.Second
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
	c.tokens[cacheKey] = tokenEntry{token: resp.AccessToken, expiresAt: time.Now().Add(ttl)}
	c.mu.Unlock()
	return resp.AccessToken, nil
}

func (c *Connector) Send(ctx context.Context, cfg *im.ChannelConfig, target im.OutboundTarget, msg im.OutboundMessage) (im.SendResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return im.SendResult{}, err
	}
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	if strings.TrimSpace(target.ID) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "目标 openid 不能为空")
	}
	payload, _ := json.Marshal(map[string]any{
		"touser":  target.ID,
		"msgtype": "text",
		"text":    map[string]any{"content": im.OutboundText(msg)},
	})
	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.accessToken(ctx, cfg)
		if err != nil {
			return im.SendResult{}, err
		}
		endpoint := apiBase(cfg) + "/cgi-bin/message/custom/send?access_token=" + url.QueryEscape(token)
		body, err := c.doPost(ctx, endpoint, payload)
		if err != nil {
			return im.SendResult{}, err
		}
		var resp tokenResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return im.SendResult{}, im.Errorf(http.StatusBadGateway, "微信公众号发送响应无效")
		}
		if resp.ErrCode != 0 {
			if attempt == 0 && isTokenExpiredCode(resp.ErrCode) {
				c.invalidateToken(cfg)
				continue
			}
			return im.SendResult{}, im.Errorf(http.StatusBadGateway, "微信公众号发送失败：%d %s", resp.ErrCode, resp.ErrMsg)
		}
		return im.SendResult{}, nil
	}
	return im.SendResult{}, im.Errorf(http.StatusBadGateway, "微信公众号发送失败：令牌刷新后仍鉴权失败")
}

func isTokenExpiredCode(code int) bool {
	switch code {
	case 40001, 40014, 42001:
		return true
	default:
		return false
	}
}

// MaxMessageBytes enforces the WeChat customer-service text limit (2048 bytes).
func (c *Connector) MaxMessageBytes(_ *im.ChannelConfig) int { return 2048 }

func (c *Connector) doGet(ctx context.Context, target string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	return c.do(req)
}

func (c *Connector) doPost(ctx context.Context, target string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req)
}

func (c *Connector) do(req *http.Request) ([]byte, error) {
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, im.Errorf(http.StatusBadGateway, "微信公众号请求失败：%v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, im.Errorf(http.StatusBadGateway, "读取微信公众号响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, im.Errorf(http.StatusBadGateway, "微信公众号返回 HTTP %d", resp.StatusCode)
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
	status.Message = "配置有效（本地校验，未探测微信 API 连通性；个人微信无官方 API，不在支持范围）"
	return status
}

var _ im.Connector = (*Connector)(nil)
