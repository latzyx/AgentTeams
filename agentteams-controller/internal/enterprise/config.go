package enterprise

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// TargetConfig describes a deployment target registered through deployment
// configuration. Remote targets keep their original runtime environment;
// managed targets run a hosted custom image.
type TargetConfig struct {
	Kind  string `json:"kind"` // "remote" | "managed"
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
	Image string `json:"image,omitempty"`
	VPC   string `json:"vpc,omitempty"`
}

// Config holds the enterprise-subscription settings. All external dependencies
// (WeCom IdP/directory, VPC, remote agents, managed images) are configurable
// and have local mock implementations so the service can run offline.
type Config struct {
	Enabled bool

	WeComEnabled   bool
	WeComMock      bool
	WeComCorpID    string
	WeComAgentID   string
	WeComSecret    string
	WeComAPIBase   string
	WeComRedirect  string
	MatrixDomain   string
	MatrixServer   string
	DashboardBase  string
	SyncInterval   int
	Targets        map[string]TargetConfig
	ContainerPref  string
	ResourcePrefix string
}

// LoadConfig reads enterprise settings from the environment.
//
// Environment variables:
//
//	AGENTTEAMS_ENTERPRISE_TARGETS   JSON map of target name -> TargetConfig
//	AGENTTEAMS_WECOM_MOCK=1         local mock IdP/directory (no WeCom account needed)
//	AGENTTEAMS_WECOM_ENABLED=false  explicitly disable WeCom even when credentials exist
//	AGENTTEAMS_WECOM_CORP_ID / _AGENT_ID / _SECRET
//	AGENTTEAMS_WECOM_API_BASE       WeCom API base (default https://qyapi.weixin.qq.com)
//	AGENTTEAMS_WECOM_REDIRECT_URL   explicit OAuth callback URL (behind a proxy)
//	AGENTTEAMS_ENTERPRISE_DASHBOARD_URL  dashboard base path (default /dashboard)
//	AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS  automatic directory sync cadence (0 = manual)
func LoadConfig() Config {
	mock := envBool("AGENTTEAMS_WECOM_MOCK")
	corp := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_CORP_ID"))
	agent := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_AGENT_ID"))
	secret := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_SECRET"))
	wecom := mock || (corp != "" && agent != "" && secret != "")
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_ENABLED")); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			wecom = v && (mock || (corp != "" && agent != "" && secret != ""))
		}
	}
	dashboard := firstNonEmpty(
		strings.TrimSpace(os.Getenv("AGENTTEAMS_ENTERPRISE_DASHBOARD_URL")),
		strings.TrimSpace(os.Getenv("AGENTTEAMS_DASHBOARD_URL")),
		"/dashboard",
	)
	if !strings.HasPrefix(dashboard, "/") && !strings.HasPrefix(dashboard, "http://") && !strings.HasPrefix(dashboard, "https://") {
		dashboard = "/" + dashboard
	}
	targets := map[string]TargetConfig{}
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_ENTERPRISE_TARGETS")); raw != "" {
		_ = json.Unmarshal([]byte(raw), &targets)
	}
	return Config{
		Enabled:       true,
		WeComEnabled:  wecom,
		WeComMock:     mock,
		WeComCorpID:   corp,
		WeComAgentID:  agent,
		WeComSecret:   secret,
		WeComAPIBase:  firstNonEmpty(os.Getenv("AGENTTEAMS_WECOM_API_BASE"), "https://qyapi.weixin.qq.com"),
		WeComRedirect: strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_REDIRECT_URL")),
		MatrixDomain:  firstNonEmpty(os.Getenv("AGENTTEAMS_MATRIX_DOMAIN"), "matrix-local.agentteams.io:8080"),
		MatrixServer:  firstNonEmpty(os.Getenv("AGENTTEAMS_MATRIX_URL"), "http://matrix-local.agentteams.io:8080"),
		DashboardBase: strings.TrimRight(dashboard, "/"),
		SyncInterval:  envInt("AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS", 0),
		Targets:       targets,
		ContainerPref: os.Getenv("AGENTTEAMS_PROXY_CONTAINER_PREFIX"),
	}
}

func envBool(key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && v
}

func envInt(key string, def int) int {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			return v
		}
	}
	return def
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
