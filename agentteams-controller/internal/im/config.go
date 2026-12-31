package im

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds the controller-level IM feature settings. IM channels are
// disabled by default; AGENTTEAMS_IM_ENABLED=1 is required to build the
// service and mount its routes.
type Config struct {
	// Enabled gates the IM service and its HTTP routes.
	Enabled bool
	// MockMode explicitly allows the built-in mock platform for local
	// development and tests. Never enable in production.
	MockMode bool
	// ConfigFile points to a JSON file with {"channels":[...]}.
	ConfigFile string
	// ChannelsJSON holds the same JSON document inline.
	ChannelsJSON string
	// CallbackBase optionally overrides the external base URL shown to
	// operators (e.g. https://agents.example.com). Empty means derive from
	// the incoming request Host.
	CallbackBase string
	// SendRetries bounds outbound send retries (default 3 attempts total).
	SendRetries int
}

// ConfigFileDocument is the schema of the startup channel configuration file
// (and AGENTTEAMS_IM_CHANNELS).
type ConfigFileDocument struct {
	Channels []ChannelConfig `json:"channels"`
}

// LoadConfig reads IM settings from the environment.
//
// Environment variables:
//
//	AGENTTEAMS_IM_ENABLED=1       enable the IM channel service (default off)
//	AGENTTEAMS_IM_MOCK=1          allow the explicit local mock platform (dev/tests only)
//	AGENTTEAMS_IM_CONFIG          path to a JSON channel configuration file
//	AGENTTEAMS_IM_CHANNELS        inline JSON channel configuration
//	AGENTTEAMS_IM_CALLBACK_BASE   external base URL for callback URLs
func LoadConfig() Config {
	retries := 3
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_SEND_RETRIES")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 10 {
			retries = v
		}
	}
	return Config{
		Enabled:      envBool("AGENTTEAMS_IM_ENABLED"),
		MockMode:     envBool("AGENTTEAMS_IM_MOCK"),
		ConfigFile:   strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CONFIG")),
		ChannelsJSON: strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CHANNELS")),
		CallbackBase: strings.TrimRight(strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CALLBACK_BASE")), "/"),
		SendRetries:  retries,
	}
}

// LoadSeeds reads the startup channel configuration from ConfigFile and/or
// ChannelsJSON. Both may be set; file channels come first.
func (c Config) LoadSeeds() ([]ChannelConfig, error) {
	var out []ChannelConfig
	if c.ConfigFile != "" {
		raw, err := os.ReadFile(c.ConfigFile)
		if err != nil {
			return nil, fmt.Errorf("read IM config file: %w", err)
		}
		channels, err := decodeConfigDocument(raw)
		if err != nil {
			return nil, fmt.Errorf("parse IM config file: %w", err)
		}
		out = append(out, channels...)
	}
	if strings.TrimSpace(c.ChannelsJSON) != "" {
		channels, err := decodeConfigDocument([]byte(c.ChannelsJSON))
		if err != nil {
			return nil, fmt.Errorf("parse AGENTTEAMS_IM_CHANNELS: %w", err)
		}
		out = append(out, channels...)
	}
	return out, nil
}

func decodeConfigDocument(raw []byte) ([]ChannelConfig, error) {
	var doc ConfigFileDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc.Channels, nil
}

func envBool(key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && v
}
