package im

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	// ReloadInterval enables periodic config file hot reload when > 0.
	ReloadInterval time.Duration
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
//	AGENTTEAMS_IM_SEND_RETRIES    total outbound attempts (default 3, max 10)
//	AGENTTEAMS_IM_RELOAD_INTERVAL config file hot-reload interval (e.g. 30s; default off)
func LoadConfig() Config {
	retries := 3
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_SEND_RETRIES")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 10 {
			retries = v
		}
	}
	var reloadInterval time.Duration
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_RELOAD_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			reloadInterval = d
		}
	}
	return Config{
		Enabled:        envBool("AGENTTEAMS_IM_ENABLED"),
		MockMode:       envBool("AGENTTEAMS_IM_MOCK"),
		ConfigFile:     strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CONFIG")),
		ChannelsJSON:   strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CHANNELS")),
		CallbackBase:   strings.TrimRight(strings.TrimSpace(os.Getenv("AGENTTEAMS_IM_CALLBACK_BASE")), "/"),
		SendRetries:    retries,
		ReloadInterval: reloadInterval,
	}
}

// LoadSeeds reads the startup channel configuration from ConfigFile and/or
// ChannelsJSON. Both may be set; file channels come first. Credential and
// option values may reference environment variables as ${NAME}; an unset
// variable fails the load so no partial configuration is applied.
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
	for i := range out {
		if err := expandChannelEnv(&out[i]); err != nil {
			return nil, fmt.Errorf("channel %q: %w", out[i].ID, err)
		}
	}
	return out, nil
}

var envRefPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandEnvString expands ${VAR} references from the process environment. An
// unset or empty variable is an error. The error names the variable only,
// never any secret value.
func ExpandEnvString(value string) (string, error) {
	if !strings.Contains(value, "${") {
		return value, nil
	}
	var missing string
	expanded := envRefPattern.ReplaceAllStringFunc(value, func(match string) string {
		name := envRefPattern.FindStringSubmatch(match)[1]
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			if missing == "" {
				missing = name
			}
			return match
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("environment variable %s is not set", missing)
	}
	if strings.Contains(expanded, "${") {
		return "", fmt.Errorf("invalid environment variable reference")
	}
	return expanded, nil
}

func expandChannelEnv(ch *ChannelConfig) error {
	for k, v := range ch.Credentials {
		expanded, err := ExpandEnvString(v)
		if err != nil {
			return fmt.Errorf("credentials.%s: %w", k, err)
		}
		ch.Credentials[k] = expanded
	}
	for k, v := range ch.Options {
		expanded, err := ExpandEnvString(v)
		if err != nil {
			return fmt.Errorf("options.%s: %w", k, err)
		}
		ch.Options[k] = expanded
	}
	return nil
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
