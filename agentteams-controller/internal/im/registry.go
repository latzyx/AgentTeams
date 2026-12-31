package im

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"sync"
)

// channelIDPattern guards channel IDs used in URLs and secret object keys.
var channelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Connector is the platform adapter contract. Implementations are stateless
// with respect to channel configuration: every method receives the channel
// config (with credentials filled in from the SecretStore) explicitly, so one
// connector instance can serve many channels of the same platform.
//
// A platform that uses a long-lived connection instead of an HTTP callback can
// implement the optional LongConnector interface below; built-in adapters use
// callbacks so they work behind the existing controller HTTP entrypoint.
type Connector interface {
	// Platform returns the registry key this connector was registered under.
	Platform() string
	// ValidateConfig rejects incomplete or malformed configuration.
	ValidateConfig(cfg *ChannelConfig) error
	// HandleCallback verifies the platform signature, decrypts the payload,
	// decodes inbound messages and returns the HTTP response the platform
	// expects (URL verification echo/challenge or empty success).
	HandleCallback(ctx context.Context, cfg *ChannelConfig, req CallbackRequest) (*CallbackResult, error)
	// Send delivers an outbound message (reply or notification) to target.
	Send(ctx context.Context, cfg *ChannelConfig, target OutboundTarget, msg OutboundMessage) (SendResult, error)
	// Health checks configuration and optionally connectivity. It reports
	// honestly whether anything beyond local configuration was verified.
	Health(ctx context.Context, cfg *ChannelConfig) HealthStatus
}

// LongConnector is an optional extension for platforms whose receive path is
// a persistent connection (for example DingTalk Stream mode). A connector that
// implements it must also implement LongConnectionMode so the service only
// starts a connection for channels configured to use it.
type LongConnector interface {
	Connector
	Start(ctx context.Context, cfg *ChannelConfig, sink func(Message)) error
}

// Factory constructs a Connector. Factories are called once per service.
type Factory func() Connector

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register adds a connector factory under platform. Intended to be called
// from package init(); duplicate registration panics so wiring mistakes
// surface at process start.
func Register(platform string, factory Factory) {
	if platform == "" || factory == nil {
		panic("im: Register requires non-empty platform and non-nil factory")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[platform]; exists {
		panic(fmt.Sprintf("im: duplicate registration for platform %q", platform))
	}
	registry[platform] = factory
}

// Lookup constructs the connector registered for platform.
func Lookup(platform string) (Connector, error) {
	registryMu.RLock()
	factory, ok := registry[platform]
	registryMu.RUnlock()
	if !ok {
		return nil, Errorf(400, "不支持的 IM 平台：%s", platform)
	}
	return factory(), nil
}

// Platforms returns all registered platform keys sorted for determinism.
func Platforms() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
