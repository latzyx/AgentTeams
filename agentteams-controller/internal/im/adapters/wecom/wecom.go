// Package wecom implements the WeCom (企业微信) self-built app callback
// connector and group-robot webhook sender.
package wecom

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im/imcrypto"
)

const Platform = im.PlatformWeCom

func init() {
	im.Register(Platform, func() im.Connector { return &Connector{} })
}

// Connector implements im.Connector for WeCom.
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

func option(cfg *im.ChannelConfig, key, def string) string {
	if cfg != nil && cfg.Options != nil {
		if v := strings.TrimSpace(cfg.Options[key]); v != "" {
			return v
		}
	}
	return def
}

func apiBase(cfg *im.ChannelConfig) string {
	return strings.TrimRight(option(cfg, "apiBase", "https://qyapi.weixin.qq.com"), "/")
}

// ValidateConfig checks the callback credentials and at least one send path
// (app message API or group robot webhook).
func (c *Connector) ValidateConfig(cfg *im.ChannelConfig) error {
	for _, key := range []string{"corpId", "token", "encodingAesKey"} {
		if cred(cfg, key) == "" {
			return im.Errorf(http.StatusBadRequest, "企业微信通道缺少凭据 %s", key)
		}
	}
	if _, err := imcrypto.AESKeyFromEncodingAESKey(cred(cfg, "encodingAesKey")); err != nil {
		return im.Errorf(http.StatusBadRequest, "企业微信 EncodingAESKey 无效：%v", err)
	}
	hasApp := cred(cfg, "agentId") != "" && cred(cfg, "secret") != ""
	hasWebhook := cred(cfg, "webhookUrl") != ""
	if !hasApp && !hasWebhook {
		return im.Errorf(http.StatusBadRequest, "企业微信通道需要配置 agentId+secret（自建应用发送）或 webhookUrl（群机器人发送）")
	}
	if hasApp {
		if _, err := strconv.Atoi(cred(cfg, "agentId")); err != nil {
			return im.Errorf(http.StatusBadRequest, "企业微信 agentId 必须是数字")
		}
	}
	if hasWebhook {
		u, err := url.Parse(cred(cfg, "webhookUrl"))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return im.Errorf(http.StatusBadRequest, "企业微信 webhookUrl 不是合法的 HTTP(S) 地址")
		}
	}
	return nil
}

type callbackEnvelope struct {
	XMLName    xml.Name `xml:"xml"`
	ToUserName string   `xml:"ToUserName"`
	FromUser   string   `xml:"FromUserName"`
	CreateTime int64    `xml:"CreateTime"`
	MsgType    string   `xml:"MsgType"`
	Content    string   `xml:"Content"`
	MsgID      string   `xml:"MsgId"`
	AgentID    string   `xml:"AgentID"`
	ChatID     string   `xml:"ChatId"`
}

type encryptedEnvelope struct {
	XMLName xml.Name `xml:"xml"`
	Encrypt string   `xml:"Encrypt"`
	AgentID string   `xml:"AgentID"`
}

func (c *Connector) HandleCallback(ctx context.Context, cfg *im.ChannelConfig, req im.CallbackRequest) (*im.CallbackResult, error) {
	if err := c.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	token := cred(cfg, "token")
	key, err := imcrypto.AESKeyFromEncodingAESKey(cred(cfg, "encodingAesKey"))
	if err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "%v", err)
	}
	timestamp := req.Query.Get("timestamp")
	nonce := req.Query.Get("nonce")
	signature := req.Query.Get("msg_signature")
	if timestamp == "" || nonce == "" || signature == "" {
		return nil, im.Errorf(http.StatusBadRequest, "缺少企业微信签名参数")
	}

	if req.Method == http.MethodGet {
		echo := req.Query.Get("echostr")
		if echo == "" {
			return nil, im.Errorf(http.StatusBadRequest, "缺少 echostr")
		}
		if !imcrypto.SHA1SignatureEqual(signature, token, timestamp, nonce, echo) {
			return nil, im.Errorf(http.StatusUnauthorized, "企业微信 URL 验证签名无效")
		}
		msg, receiveID, err := imcrypto.DecryptAESPayload(key, echo)
		if err != nil {
			return nil, im.Errorf(http.StatusUnauthorized, "企业微信加密消息解密失败")
		}
		if corp := cred(cfg, "corpId"); receiveID != "" && receiveID != corp {
			return nil, im.Errorf(http.StatusUnauthorized, "企业微信消息接收方不匹配")
		}
		return &im.CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: msg}, nil
	}

	var env encryptedEnvelope
	if err := xml.Unmarshal(req.Body, &env); err != nil || strings.TrimSpace(env.Encrypt) == "" {
		return nil, im.Errorf(http.StatusBadRequest, "企业微信回调报文格式无效")
	}
	if !imcrypto.SHA1SignatureEqual(signature, token, timestamp, nonce, env.Encrypt) {
		return nil, im.Errorf(http.StatusUnauthorized, "企业微信消息签名无效")
	}
	plain, receiveID, err := imcrypto.DecryptAESPayload(key, env.Encrypt)
	if err != nil {
		return nil, im.Errorf(http.StatusUnauthorized, "企业微信消息解密失败")
	}
	if corp := cred(cfg, "corpId"); receiveID != "" && receiveID != corp {
		return nil, im.Errorf(http.StatusUnauthorized, "企业微信消息接收方不匹配")
	}
	var msgXML callbackEnvelope
	if err := xml.Unmarshal(plain, &msgXML); err != nil {
		return nil, im.Errorf(http.StatusBadRequest, "企业微信明文报文解析失败")
	}
	result := &im.CallbackResult{Status: http.StatusOK, ContentType: "text/plain", Body: []byte("")}
	if !strings.EqualFold(msgXML.MsgType, "text") || strings.TrimSpace(msgXML.Content) == "" {
		return result, nil
	}
	chatID := msgXML.FromUser
	chatType := "single"
	if strings.TrimSpace(msgXML.ChatID) != "" {
		chatID = msgXML.ChatID
		chatType = "group"
	}
	result.Messages = []im.Message{{
		ID:         msgXML.MsgID,
		SenderID:   msgXML.FromUser,
		ChatID:     chatID,
		ChatType:   chatType,
		Text:       msgXML.Content,
		Timestamp:  msgXML.CreateTime,
		SenderName: "",
		Raw:        map[string]any{"toUser": msgXML.ToUserName, "agentId": msgXML.AgentID},
	}}
	return result, nil
}

type apiResponse struct {
	ErrCode     int    `json:"errcode"`
	ErrMsg      string `json:"errmsg"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

func (c *Connector) accessToken(ctx context.Context, cfg *im.ChannelConfig) (string, error) {
	corpID, secret := cred(cfg, "corpId"), cred(cfg, "secret")
	cacheKey := apiBase(cfg) + "|" + corpID + "|" + secret
	c.mu.Lock()
	if c.tokens != nil {
		if entry, ok := c.tokens[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
			c.mu.Unlock()
			return entry.token, nil
		}
	}
	c.mu.Unlock()

	u := apiBase(cfg) + "/cgi-bin/gettoken?corpid=" + url.QueryEscape(corpID) + "&corpsecret=" + url.QueryEscape(secret)
	body, err := c.doGet(ctx, u)
	if err != nil {
		return "", err
	}
	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", im.Errorf(http.StatusBadGateway, "企业微信 token 响应无效")
	}
	if resp.ErrCode != 0 || resp.AccessToken == "" {
		return "", im.Errorf(http.StatusBadGateway, "企业微信获取 access_token 失败：%d %s", resp.ErrCode, resp.ErrMsg)
	}
	ttl := time.Duration(resp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	if ttl > 2*time.Minute {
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
	if strings.TrimSpace(msg.Text) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	if strings.TrimSpace(target.ID) == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "目标 ID 不能为空")
	}
	webhookURL := cred(cfg, "webhookUrl")
	if target.Kind == "robot" || (webhookURL != "" && option(cfg, "sendMode", "") == "webhook") {
		return c.sendWebhook(ctx, webhookURL, msg)
	}
	if cred(cfg, "secret") == "" || cred(cfg, "agentId") == "" {
		if webhookURL != "" {
			return c.sendWebhook(ctx, webhookURL, msg)
		}
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "企业微信发送凭据不完整")
	}
	token, err := c.accessToken(ctx, cfg)
	if err != nil {
		return im.SendResult{}, err
	}
	if target.Kind == "chat" {
		payload := map[string]any{
			"chatid":  target.ID,
			"msgtype": "text",
			"text":    map[string]any{"content": msg.Text},
		}
		return c.postAPI(ctx, apiBase(cfg)+"/cgi-bin/appchat/send?access_token="+url.QueryEscape(token), payload)
	}
	agentID, err := strconv.Atoi(cred(cfg, "agentId"))
	if err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "企业微信 agentId 无效")
	}
	payload := map[string]any{
		"touser":  target.ID,
		"msgtype": "text",
		"agentid": agentID,
		"text":    map[string]any{"content": msg.Text},
		"safe":    0,
	}
	return c.postAPI(ctx, apiBase(cfg)+"/cgi-bin/message/send?access_token="+url.QueryEscape(token), payload)
}

func (c *Connector) postAPI(ctx context.Context, target string, payload any) (im.SendResult, error) {
	raw, _ := json.Marshal(payload)
	body, err := c.doPost(ctx, target, raw)
	if err != nil {
		return im.SendResult{}, err
	}
	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "企业微信发送响应无效")
	}
	if resp.ErrCode != 0 {
		status := http.StatusBadGateway
		if resp.ErrCode == 40014 || resp.ErrCode == 42001 || resp.ErrCode == 40001 {
			status = http.StatusBadGateway
		}
		return im.SendResult{}, im.Errorf(status, "企业微信发送失败：%d %s", resp.ErrCode, resp.ErrMsg)
	}
	return im.SendResult{}, nil
}

func (c *Connector) sendWebhook(ctx context.Context, webhookURL string, msg im.OutboundMessage) (im.SendResult, error) {
	if webhookURL == "" {
		return im.SendResult{}, im.Errorf(http.StatusBadRequest, "企业微信通道未配置 webhookUrl")
	}
	payload := map[string]any{"msgtype": "text", "text": map[string]any{"content": msg.Text}}
	raw, _ := json.Marshal(payload)
	body, err := c.doPost(ctx, webhookURL, raw)
	if err != nil {
		return im.SendResult{}, err
	}
	var resp apiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "企业微信机器人响应无效")
	}
	if resp.ErrCode != 0 {
		return im.SendResult{}, im.Errorf(http.StatusBadGateway, "企业微信机器人发送失败：%d %s", resp.ErrCode, resp.ErrMsg)
	}
	return im.SendResult{}, nil
}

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
		return nil, im.Errorf(http.StatusBadGateway, "企业微信请求失败：%v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, im.Errorf(http.StatusBadGateway, "读取企业微信响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, im.Errorf(http.StatusBadGateway, "企业微信返回 HTTP %d", resp.StatusCode)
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
	status.Message = "配置有效（本地校验，未探测企业微信 API 连通性）"
	return status
}

var _ im.Connector = (*Connector)(nil)
