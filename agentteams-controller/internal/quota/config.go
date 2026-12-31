package quota

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Config controls the quota feature. Disabled by default so existing
// deployments, tests and enterprise behaviour are unchanged until an admin
// opts in.
type Config struct {
	Enabled bool
	// Org is the top-level subject name used for organization-wide policies
	// and aggregation. The deployment is a single organization in P0.
	Org string
	// ReservationTTL bounds how long an unreleased reservation (for example a
	// crashed task dispatch) counts against a limit before reconcile purges it.
	ReservationTTL time.Duration
	// PolicyCacheTTL bounds staleness of the hot-path policy cache.
	PolicyCacheTTL time.Duration
}

// DefaultOrg is the organization subject name when none is configured.
const DefaultOrg = "default"

// LoadConfig reads the quota feature configuration from the environment.
func LoadConfig() Config {
	cfg := Config{
		Enabled:        false,
		Org:            DefaultOrg,
		ReservationTTL: 72 * time.Hour,
		PolicyCacheTTL: 2 * time.Second,
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_QUOTA_ENABLED")); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			cfg.Enabled = v
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_QUOTA_ORG")); raw != "" {
		cfg.Org = raw
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_QUOTA_RESERVATION_TTL_HOURS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 24*365 {
			cfg.ReservationTTL = time.Duration(v) * time.Hour
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_QUOTA_POLICY_CACHE_MS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 && v <= 60000 {
			cfg.PolicyCacheTTL = time.Duration(v) * time.Millisecond
		}
	}
	if cfg.Org == "" {
		cfg.Org = DefaultOrg
	}
	return cfg
}
