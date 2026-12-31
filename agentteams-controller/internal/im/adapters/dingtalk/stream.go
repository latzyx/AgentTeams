package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/im"
)

type gatewayOpenRequest struct {
	ClientID      string                `json:"clientId"`
	ClientSecret  string                `json:"clientSecret"`
	Subscriptions []gatewaySubscription `json:"subscriptions"`
	UA            string                `json:"ua,omitempty"`
}

type gatewaySubscription struct {
	Type  string `json:"type"`
	Topic string `json:"topic"`
}

type gatewayOpenResponse struct {
	Endpoint string `json:"endpoint"`
	Ticket   string `json:"ticket"`
}

type streamFrame struct {
	Type    string            `json:"type"`
	Headers map[string]string `json:"headers"`
	Data    json.RawMessage   `json:"data"`
}

// streamAck is the acknowledgement frame expected by the DingTalk Stream
// gateway. Every received frame is acknowledged with the same messageId.
type streamAck struct {
	Code    int               `json:"code"`
	Headers map[string]string `json:"headers"`
	Message string            `json:"message"`
	Data    string            `json:"data"`
}

// openStreamGateway registers the Stream client and returns the WebSocket
// endpoint plus ticket.
func (c *Connector) openStreamGateway(ctx context.Context, cfg *im.ChannelConfig) (gatewayOpenResponse, error) {
	payload, _ := json.Marshal(gatewayOpenRequest{
		ClientID:     cred(cfg, "clientId"),
		ClientSecret: cred(cfg, "clientSecret"),
		Subscriptions: []gatewaySubscription{{
			Type:  "EVENT",
			Topic: "/v1.0/im/bot/messages/get",
		}},
		UA: "agentteams-im/1.0",
	})
	endpoint := apiBase(cfg) + "/v1.0/gateway/connections/open"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return gatewayOpenResponse{}, im.Errorf(http.StatusBadRequest, "钉钉 Stream 网关地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return gatewayOpenResponse{}, im.Errorf(http.StatusBadGateway, "连接钉钉 Stream 网关失败：%v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return gatewayOpenResponse{}, im.Errorf(http.StatusBadGateway, "钉钉 Stream 网关返回 HTTP %d", resp.StatusCode)
	}
	var out gatewayOpenResponse
	if err := json.Unmarshal(body, &out); err != nil || strings.TrimSpace(out.Endpoint) == "" {
		return gatewayOpenResponse{}, im.Errorf(http.StatusBadGateway, "钉钉 Stream 网关响应无效")
	}
	return out, nil
}

func streamWebSocketURL(endpoint, ticket string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid endpoint")
	}
	q := u.Query()
	if strings.TrimSpace(ticket) != "" {
		q.Set("ticket", ticket)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func streamAckFor(frame streamFrame) []byte {
	messageID := frame.Headers["messageId"]
	headers := map[string]string{
		"messageId":   messageID,
		"contentType": "application/json",
	}
	if topic := frame.Headers["topic"]; topic == "ping" {
		headers["topic"] = "ping"
	}
	raw, _ := json.Marshal(streamAck{Code: 200, Headers: headers, Message: "OK", Data: "{}"})
	return raw
}

// Start runs the DingTalk Stream long connection until ctx is cancelled or
// the connection fails. It registers with the gateway, dials the WebSocket
// endpoint, acknowledges ping/callback frames and forwards decoded bot
// messages to sink. The service owns reconnection with backoff.
func (c *Connector) Start(ctx context.Context, cfg *im.ChannelConfig, sink func(im.Message)) error {
	if err := c.ValidateConfig(cfg); err != nil {
		return err
	}
	if !c.UsesLongConnection(cfg) {
		return im.Errorf(http.StatusBadRequest, "钉钉通道未配置为 Stream 模式")
	}
	open, err := c.openStreamGateway(ctx, cfg)
	if err != nil {
		return err
	}
	wsURL, err := streamWebSocketURL(open.Endpoint, open.Ticket)
	if err != nil {
		return im.Errorf(http.StatusBadGateway, "钉钉 Stream WebSocket 地址无效")
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return im.Errorf(http.StatusBadGateway, "连接钉钉 Stream WebSocket 失败：%v", err)
	}
	defer conn.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return im.Errorf(http.StatusBadGateway, "读取钉钉 Stream 帧失败：%v", err)
		}
		var frame streamFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}
		frameType := strings.ToUpper(strings.TrimSpace(frame.Type))
		topic := strings.TrimSpace(frame.Headers["topic"])
		if frameType == "SYSTEM" && topic == "ping" {
			if err := conn.WriteMessage(websocket.TextMessage, streamAckFor(frame)); err != nil {
				return im.Errorf(http.StatusBadGateway, "发送钉钉 Stream 心跳响应失败：%v", err)
			}
			continue
		}
		if frameType == "SYSTEM" {
			_ = conn.WriteMessage(websocket.TextMessage, streamAckFor(frame))
			continue
		}
		if frameType == "CALLBACK" || topic == "/v1.0/im/bot/messages/get" {
			if err := conn.WriteMessage(websocket.TextMessage, streamAckFor(frame)); err != nil {
				return im.Errorf(http.StatusBadGateway, "发送钉钉 Stream 响应失败：%v", err)
			}
			var incoming callbackMessage
			if err := json.Unmarshal(frame.Data, &incoming); err != nil {
				continue
			}
			msg := decodeBotMessage(incoming)
			msg.Platform = im.PlatformDingTalk
			if strings.TrimSpace(msg.Text) == "" {
				continue
			}
			if sink != nil {
				sink(msg)
			}
		}
	}
}
