// Package im implements the configurable IM channel framework: a registry of
// platform connectors, a persisted channel/route configuration, a callback HTTP
// endpoint, and delivery of messages into the existing AgentTeams (Matrix /
// Human / task) conversation system.
//
// Platform adapters live under internal/im/adapters/* and register themselves
// with Register from init(). Adding a platform never requires changing this
// package or its callers.
package im

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Registered platform identifiers. Platform strings are open-ended: adapters
// may register additional platforms at init time; these constants only name
// the built-in adapters.
const (
	PlatformWeCom          = "wecom"
	PlatformDingTalk       = "dingtalk"
	PlatformFeishu         = "feishu"
	PlatformWeChatOfficial = "wechat_official"
	PlatformMock           = "mock"
)

// Message is the normalized inbound IM message model shared by all adapters.
type Message struct {
	ID         string         `json:"id"`
	ChannelID  string         `json:"channelId,omitempty"`
	Platform   string         `json:"platform,omitempty"`
	SenderID   string         `json:"senderId"`
	SenderName string         `json:"senderName,omitempty"`
	ChatID     string         `json:"chatId"`
	ChatType   string         `json:"chatType"` // single | group
	Text       string         `json:"text"`
	Mentions   []string       `json:"mentions,omitempty"`
	ReplyTo    string         `json:"replyTo,omitempty"`
	Timestamp  int64          `json:"timestamp,omitempty"`
	Raw        map[string]any `json:"-"`
}

// OutboundTarget selects the destination of an outbound message.
// Kind is platform-specific ("user"/"chat"/"open_id"/"robot", ...); adapters
// fall back to their configured default when Kind is empty.
type OutboundTarget struct {
	ID   string `json:"id"`
	Kind string `json:"kind,omitempty"`
}

// OutboundMessage is the normalized outbound message payload.
type OutboundMessage struct {
	Text    string `json:"text"`
	ReplyTo string `json:"replyTo,omitempty"`
}

// SendResult is returned by Connector.Send.
type SendResult struct {
	MessageID string `json:"messageId,omitempty"`
}

// HealthStatus is the structured result of a channel health check.
type HealthStatus struct {
	OK         bool   `json:"ok"`
	Platform   string `json:"platform"`
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Message    string `json:"message,omitempty"`
	CheckedAt  string `json:"checkedAt,omitempty"`
}

// CallbackRequest is the transport-agnostic inbound HTTP request handed to a
// connector for signature verification and decoding.
type CallbackRequest struct {
	Method string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// CallbackResult is what a connector returns to the webhook handler. Body is
// written verbatim to the platform (URL verification echo, challenge JSON,
// "success", empty 200, ...). Messages are normalized inbound messages to
// route into AgentTeams.
type CallbackResult struct {
	Status      int
	ContentType string
	Body        []byte
	Messages    []Message
}

// Whitelist restricts which senders/chats may use a channel. An empty list
// imposes no restriction for that dimension; when both are set, both must
// match.
type Whitelist struct {
	SenderIDs []string `json:"senderIds,omitempty"`
	ChatIDs   []string `json:"chatIds,omitempty"`
}

// RouteMatch selects which inbound messages a route applies to. An empty
// match is the default route. Prefixes are matched case-insensitively against
// the trimmed message text.
type RouteMatch struct {
	Default   bool     `json:"default,omitempty"`
	SenderIDs []string `json:"senderIds,omitempty"`
	ChatIDs   []string `json:"chatIds,omitempty"`
	Prefixes  []string `json:"prefixes,omitempty"`
}

// RouteTarget names the existing AgentTeams conversation target:
//   - "room": an existing Matrix room ID (target.Name starts with "!")
//   - "team": a Team CR; targets its TeamRoomID (target.Room == "leader-dm"
//     selects LeaderDMRoomID)
//   - "worker": a Worker CR; targets its personal Status.RoomID
//
// Human optionally names the existing Human CR whose Matrix identity is used
// to inject the message. When empty the deliverer resolves the Human whose
// spec.identitySource matches (platform, senderId).
type RouteTarget struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Room  string `json:"room,omitempty"`
	Human string `json:"human,omitempty"`
}

// Route maps matching inbound messages to an AgentTeams conversation target.
type Route struct {
	Name   string      `json:"name"`
	Match  RouteMatch  `json:"match"`
	Target RouteTarget `json:"target"`
}

// ChannelConfig is the persisted and API-facing channel configuration.
// Credentials are never persisted in the state document: the state copy has
// Credentials == nil and carries CredentialFields (names only). The service
// fills Credentials in memory from the write-only SecretStore before invoking
// a connector.
type ChannelConfig struct {
	ID                 string            `json:"id"`
	Platform           string            `json:"platform"`
	Name               string            `json:"name,omitempty"`
	Enabled            bool              `json:"enabled"`
	Options            map[string]string `json:"options,omitempty"`
	Credentials        map[string]string `json:"credentials,omitempty"`
	CredentialFields   []string          `json:"credentialFields,omitempty"`
	Routes             []Route           `json:"routes,omitempty"`
	Whitelist          Whitelist         `json:"whitelist,omitempty"`
	RateLimitPerMinute int               `json:"rateLimitPerMinute,omitempty"`
	CreatedAt          string            `json:"createdAt,omitempty"`
	UpdatedAt          string            `json:"updatedAt,omitempty"`
}

// ChannelView is the redacted channel representation returned by the admin
// API. Credential values are write-only and never included; only the set of
// configured field names is exposed.
type ChannelView struct {
	ID                 string            `json:"id"`
	Platform           string            `json:"platform"`
	Name               string            `json:"name,omitempty"`
	Enabled            bool              `json:"enabled"`
	Options            map[string]string `json:"options,omitempty"`
	CredentialFields   []string          `json:"credentialFields,omitempty"`
	CredentialsSet     map[string]bool   `json:"credentialsSet,omitempty"`
	Routes             []Route           `json:"routes,omitempty"`
	Whitelist          Whitelist         `json:"whitelist,omitempty"`
	RateLimitPerMinute int               `json:"rateLimitPerMinute,omitempty"`
	CallbackPath       string            `json:"callbackPath"`
	CreatedAt          string            `json:"createdAt,omitempty"`
	UpdatedAt          string            `json:"updatedAt,omitempty"`
}

// View returns the redacted API view of the channel.
func (c *ChannelConfig) View() ChannelView {
	fields := append([]string(nil), c.CredentialFields...)
	set := make(map[string]bool, len(fields))
	for _, f := range fields {
		set[f] = true
	}
	view := ChannelView{
		ID:                 c.ID,
		Platform:           c.Platform,
		Name:               c.Name,
		Enabled:            c.Enabled,
		Options:            cloneStringMap(c.Options),
		CredentialFields:   fields,
		CredentialsSet:     set,
		Routes:             append([]Route(nil), c.Routes...),
		Whitelist:          c.Whitelist,
		RateLimitPerMinute: c.RateLimitPerMinute,
		CallbackPath:       CallbackPath(c.ID),
		CreatedAt:          c.CreatedAt,
		UpdatedAt:          c.UpdatedAt,
	}
	return view
}

// CallbackPath is the public webhook path for a channel.
func CallbackPath(channelID string) string {
	return "/api/v1/im/webhook/" + channelID
}

// InboundDelivery is handed to a Deliverer after routing succeeds.
type InboundDelivery struct {
	ChannelID string
	Platform  string
	Message   Message
	Route     Route
}

// DeliveryReceipt reports where the inbound message landed. SenderMatrixUserID
// identifies the acting existing Human's Matrix user; replies from other
// senders in RoomID are relayed back to the IM chat.
type DeliveryReceipt struct {
	RoomID             string
	SenderMatrixUserID string
	HumanName          string
}

// Deliverer injects an inbound IM message into the existing AgentTeams
// conversation system. The server package provides the Matrix implementation;
// tests use a fake.
type Deliverer interface {
	DeliverInbound(ctx context.Context, d InboundDelivery) (DeliveryReceipt, error)
}

// RoomBinding remembers which IM conversation an AgentTeams Matrix room is
// bound to, so agent replies can be relayed back to the chat.
type RoomBinding struct {
	RoomID             string `json:"roomId"`
	ChannelID          string `json:"channelId"`
	ChatID             string `json:"chatId"`
	ChatType           string `json:"chatType,omitempty"`
	SenderID           string `json:"senderId"`
	SenderMatrixUserID string `json:"senderMatrixUserId,omitempty"`
	HumanName          string `json:"humanName,omitempty"`
	RouteName          string `json:"routeName,omitempty"`
	UpdatedAt          string `json:"updatedAt,omitempty"`
}

// State is the persisted IM configuration document. It never contains
// credential values.
type State struct {
	Channels map[string]*ChannelConfig `json:"channels"`
	Bindings []RoomBinding             `json:"bindings,omitempty"`

	etag      string
	persisted bool
}

func newState() *State {
	return &State{Channels: map[string]*ChannelConfig{}}
}

func (s *State) ensure() {
	if s.Channels == nil {
		s.Channels = map[string]*ChannelConfig{}
	}
	// Defence in depth: a hand-edited or legacy state document must never
	// retain plaintext credential values.
	for _, ch := range s.Channels {
		if ch != nil && len(ch.Credentials) > 0 {
			ch.Credentials = nil
		}
	}
}

// Error carries an HTTP status and a user-facing message. Adapters return
// errors created with Errorf for verification/configuration failures.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// Errorf builds a coded error.
func Errorf(status int, format string, args ...any) error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// StatusOf maps an error to an HTTP status code.
func StatusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	if e, ok := err.(*Error); ok && e.Status > 0 {
		return e.Status
	}
	return http.StatusBadGateway
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// NormalizeChatType maps platform variants onto "single" or "group".
func NormalizeChatType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "group", "2", "room", "chat":
		return "group"
	default:
		return "single"
	}
}

// ValidateChannelConfig performs platform-independent validation. Platform
// specific validation is delegated to the connector.
func ValidateChannelConfig(cfg *ChannelConfig) error {
	if cfg == nil {
		return Errorf(http.StatusBadRequest, "通道配置不能为空")
	}
	if !channelIDPattern.MatchString(cfg.ID) {
		return Errorf(http.StatusBadRequest, "通道 ID 只能包含小写字母、数字、下划线和连字符，且长度不超过 64")
	}
	if strings.TrimSpace(cfg.Platform) == "" {
		return Errorf(http.StatusBadRequest, "platform 不能为空")
	}
	if cfg.RateLimitPerMinute < 0 || cfg.RateLimitPerMinute > 10000 {
		return Errorf(http.StatusBadRequest, "rateLimitPerMinute 必须在 0 到 10000 之间")
	}
	seen := map[string]bool{}
	for i, r := range cfg.Routes {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			return Errorf(http.StatusBadRequest, "第 %d 条路由缺少 name", i+1)
		}
		if seen[name] {
			return Errorf(http.StatusBadRequest, "路由名称重复：%s", name)
		}
		seen[name] = true
		switch r.Target.Kind {
		case "room":
			if !strings.HasPrefix(r.Target.Name, "!") || len(r.Target.Name) > 255 {
				return Errorf(http.StatusBadRequest, "路由 %s 的 room 目标必须是 Matrix 房间 ID（以 ! 开头）", name)
			}
		case "team", "worker":
			if strings.TrimSpace(r.Target.Name) == "" {
				return Errorf(http.StatusBadRequest, "路由 %s 的 target.name 不能为空", name)
			}
		default:
			return Errorf(http.StatusBadRequest, "路由 %s 的 target.kind 必须是 room、team 或 worker", name)
		}
	}
	return nil
}

// MarshalState encodes the state document without credential values.
func MarshalState(s *State) ([]byte, error) {
	copyState := &State{Channels: make(map[string]*ChannelConfig, len(s.Channels)), Bindings: s.Bindings}
	for id, ch := range s.Channels {
		if ch == nil {
			continue
		}
		cp := *ch
		cp.Credentials = nil
		cp.Options = cloneStringMap(ch.Options)
		cp.CredentialFields = append([]string(nil), ch.CredentialFields...)
		cp.Routes = append([]Route(nil), ch.Routes...)
		copyState.Channels[id] = &cp
	}
	return json.Marshal(copyState)
}
