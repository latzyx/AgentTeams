package enterprise

import (
	"crypto/tls"
	"crypto/x509"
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

var pinnedImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$`)

func (c *Config) addManagedAgents(raw string) error {
	var agents map[string]managedAgent
	if strictJSON(strings.NewReader(raw), &agents) != nil || agents == nil {
		return errors.New("invalid AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS")
	}
	if c.Targets == nil {
		c.Targets = make(map[string]Target)
	}
	for name, a := range agents {
		host := strings.Split(a.Service, ".")
		_, exists := c.Targets[name]
		if exists || !namePattern.MatchString(name) || strings.HasSuffix(name, "-") || !pinnedImage.MatchString(a.Image) ||
			len(host) != 3 || host[2] != "svc" || len(validation.IsDNS1035Label(host[0])) != 0 || len(validation.IsDNS1123Label(host[1])) != 0 {
			return errors.New("invalid managed Agent alias, Service or image digest")
		}
		env := "AGENTTEAMS_MANAGED_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		origin := "https://" + a.Service
		t := Target{Kind: "remote", URL: origin + "/v1/chat/completions", HealthURL: origin + "/health",
			Model: a.Model, Token: os.Getenv(env + "_TOKEN"), image: a.Image}
		roots := x509.NewCertPool()
		if !t.valid() || !roots.AppendCertsFromPEM([]byte(os.Getenv(env+"_CA"))) {
			return errors.New("invalid managed Agent configuration for " + name + ", check model, bearer token and CA certificate")
		}
		// Cluster-only names never use an environment proxy. Do not install a
		// workload CA in the process-wide trust store.
		t.client = upstreamClient(&http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second,
			MaxIdleConnsPerHost: 8,
		})
		c.Targets[name] = t
	}
	return nil
}

func upstreamClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Timeout: 300 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
