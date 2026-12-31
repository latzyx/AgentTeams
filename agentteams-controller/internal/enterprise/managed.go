package enterprise

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Helm supplies this non-secret inventory. Each workload has its own bearer
// token and trust root, independent of remote targets and the WeCom app.
type managedAgent struct {
	Service string `json:"service"`
	Image   string `json:"image"`
	Model   string `json:"model"`
}

var (
	pinnedImage    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
	managedPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
)

func decodeManagedAgents(raw string) (map[string]managedAgent, error) {
	var agents map[string]managedAgent
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&agents); err != nil || agents == nil {
		return nil, errors.New("invalid AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS")
	}
	if dec.Decode(new(any)) == nil {
		return nil, errors.New("invalid AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS")
	}
	return agents, nil
}

func (c *Config) addManagedAgents(raw string) error {
	agents, err := decodeManagedAgents(raw)
	if err != nil {
		return err
	}
	if c.Targets == nil {
		c.Targets = make(map[string]TargetConfig)
	}
	added := make(map[string]TargetConfig, len(agents))
	for name, a := range agents {
		host := strings.Split(a.Service, ".")
		_, exists := c.Targets[name]
		_, duplicate := added[name]
		if exists || duplicate || !managedPattern.MatchString(name) || strings.HasSuffix(name, "-") || !pinnedImage.MatchString(a.Image) ||
			len(host) != 3 || host[2] != "svc" || len(validation.IsDNS1035Label(host[0])) != 0 || len(validation.IsDNS1123Label(host[1])) != 0 {
			return errors.New("invalid managed Agent alias, Service or image digest")
		}
		env := "AGENTTEAMS_MANAGED_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		origin := "https://" + a.Service
		token := os.Getenv(env + "_TOKEN")
		if strings.TrimSpace(a.Model) == "" || len(a.Model) > 256 || strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
			return errors.New("invalid managed Agent configuration for " + name + ", check model and bearer token")
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(os.Getenv(env + "_CA"))) {
			return errors.New("invalid managed Agent configuration for " + name + ", check CA certificate")
		}
		// Cluster-only names never use an environment proxy. Do not install a
		// workload CA in the process-wide trust store.
		client := upstreamClient(&http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second,
			MaxIdleConnsPerHost: 8,
		})
		added[name] = TargetConfig{
			Kind:      "managed",
			URL:       origin + "/v1/chat/completions",
			HealthURL: origin + "/health",
			Token:     token,
			Image:     a.Image,
			Model:     a.Model,
			client:    client,
		}
	}
	for name, target := range added {
		c.Targets[name] = target
	}
	return nil
}

func upstreamClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Timeout: 300 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
