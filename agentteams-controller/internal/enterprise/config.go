package enterprise

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// TargetConfig describes a deployment target registered through deployment
// configuration. Remote targets keep their original runtime environment;
// managed targets run a hosted custom image.
type TargetConfig struct {
	Kind      string `json:"kind"` // "remote" | "managed"
	URL       string `json:"url,omitempty"`
	Token     string `json:"token,omitempty"`
	Image     string `json:"image,omitempty"`
	VPC       string `json:"vpc,omitempty"`
	Model     string `json:"model,omitempty"`
	HealthURL string `json:"healthUrl,omitempty"`

	// client is an optional per-target HTTP client carrying a private CA
	// trust root (managed Agents). It is never serialized.
	client *http.Client
}

// Config holds the enterprise-subscription settings. All external dependencies
// (WeCom IdP/directory, VPC, remote agents, managed images) are configurable
// and have local mock implementations so the service can run offline in an
// explicit mock mode (AGENTTEAMS_ENTERPRISE_MOCK=1).
type Config struct {
	// Enabled gates the whole enterprise API surface. It is off by default.
	Enabled bool
	// MockMode explicitly enables local mock IdP/directory and mock fallbacks
	// (Matrix offline state, mock chat responses). It must never be enabled
	// in production deployments and is required for WeComMock.
	MockMode bool

	WeComEnabled   bool
	WeComMock      bool
	WeComCorpID    string
	WeComAgentID   string
	WeComSecret    string
	WeComAPIBase   string
	WeComOAuthBase string
	WeComRootDept  int
	WeComRedirect  string
	MatrixDomain   string
	MatrixServer   string
	DashboardBase  string
	SyncInterval   int
	Targets        map[string]TargetConfig

	// Experimental capability flags. All are off by default; see
	// docs/design/enterprise.md for their exact implementation status.
	MCPEnabled       bool
	CloudEnabled     bool
	AutoscaleEnabled bool
}

// LoadConfig reads enterprise settings from the environment.
//
// Environment variables:
//
//	AGENTTEAMS_ENTERPRISE_ENABLED=1        enable the enterprise API (default off)
//	AGENTTEAMS_ENTERPRISE_MOCK=1           explicit local mock mode (dev/tests only)
//	AGENTTEAMS_WECOM_MOCK=1                local mock IdP/directory (requires ENTERPRISE_MOCK)
//	AGENTTEAMS_WECOM_ENABLED=false         explicitly disable WeCom even when credentials exist
//	AGENTTEAMS_WECOM_CORP_ID / _AGENT_ID / _SECRET
//	AGENTTEAMS_WECOM_API_BASE              WeCom API base (default https://qyapi.weixin.qq.com)
//	AGENTTEAMS_WECOM_OAUTH_BASE            WeCom OAuth authorize base (default https://open.weixin.qq.com)
//	AGENTTEAMS_WECOM_ROOT_DEPARTMENT       directory root department id (default 1)
//	AGENTTEAMS_WECOM_REDIRECT_URL          explicit OAuth callback URL (behind a proxy)
//	AGENTTEAMS_ENTERPRISE_DASHBOARD_URL    dashboard base path (default /dashboard)
//	AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS automatic directory sync cadence (0 = manual)
//	AGENTTEAMS_ENTERPRISE_TARGETS          JSON map target name -> TargetConfig
//	AGENTTEAMS_ENTERPRISE_MCP_ENABLED       experimental MCP tool-policy registry
//	AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED     experimental cloud/VPC/remote/image registry
//	AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED experimental autoscale policy/reporting
func LoadConfig() Config {
	mockMode := envBool("AGENTTEAMS_ENTERPRISE_MOCK")
	corp := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_CORP_ID"))
	agent := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_AGENT_ID"))
	secret := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_SECRET"))
	if mockMode && (corp != "" || agent != "" || secret != "") {
		log.Printf("[enterprise] AGENTTEAMS_ENTERPRISE_MOCK ignored: real WeCom credentials are configured")
		mockMode = false
	}
	mockRequested := envBool("AGENTTEAMS_WECOM_MOCK")
	if mockRequested && !mockMode {
		log.Printf("[enterprise] AGENTTEAMS_WECOM_MOCK=1 ignored: set AGENTTEAMS_ENTERPRISE_MOCK=1 without real credentials to enable explicit mock mode")
	}
	wecomMock := mockRequested && mockMode
	wecom := wecomMock || (corp != "" && agent != "" && secret != "")
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_ENABLED")); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			wecom = v && (wecomMock || (corp != "" && agent != "" && secret != ""))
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
	return cfgWithManagedAgents(Config{
		Enabled:          envBool("AGENTTEAMS_ENTERPRISE_ENABLED"),
		MockMode:         mockMode,
		WeComEnabled:     wecom,
		WeComMock:        wecomMock,
		WeComCorpID:      corp,
		WeComAgentID:     agent,
		WeComSecret:      secret,
		WeComAPIBase:     firstNonEmpty(os.Getenv("AGENTTEAMS_WECOM_API_BASE"), "https://qyapi.weixin.qq.com"),
		WeComOAuthBase:   firstNonEmpty(os.Getenv("AGENTTEAMS_WECOM_OAUTH_BASE"), "https://open.weixin.qq.com"),
		WeComRootDept:    envInt("AGENTTEAMS_WECOM_ROOT_DEPARTMENT", 1),
		WeComRedirect:    strings.TrimSpace(os.Getenv("AGENTTEAMS_WECOM_REDIRECT_URL")),
		MatrixDomain:     firstNonEmpty(os.Getenv("AGENTTEAMS_MATRIX_DOMAIN"), "matrix-local.agentteams.io:8080"),
		MatrixServer:     firstNonEmpty(os.Getenv("AGENTTEAMS_MATRIX_URL"), "http://matrix-local.agentteams.io:8080"),
		DashboardBase:    strings.TrimRight(dashboard, "/"),
		SyncInterval:     envInt("AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS", 0),
		Targets:          targets,
		MCPEnabled:       envBool("AGENTTEAMS_ENTERPRISE_MCP_ENABLED"),
		CloudEnabled:     envBool("AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED"),
		AutoscaleEnabled: envBool("AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED"),
	})
}

func cfgWithManagedAgents(cfg Config) Config {
	if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS")); raw != "" {
		if err := cfg.addManagedAgents(raw); err != nil {
			log.Printf("[enterprise] AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS ignored: %v", err)
		}
	}
	return cfg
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
