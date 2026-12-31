package enterprise

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedAgentUsesPinnedImageAndPrivateTLS(t *testing.T) {
	const token = "managed-test-only"
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(204)
		case "/v1/chat/completions":
			fmt.Fprint(w, `{"choices":[{"message":{"content":"from managed Agent"}}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer service.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw})
	t.Setenv("AGENTTEAMS_MANAGED_HELP_V1_CA", string(cert))
	t.Setenv("AGENTTEAMS_MANAGED_HELP_V1_TOKEN", token)
	a := managedAgent{Service: "release-agent-help-v1.apps.svc", Image: "registry.example/agent@sha256:" + strings.Repeat("a", 64), Model: "backend"}
	create := func(cfg *Config, name string, spec managedAgent) error {
		raw, err := json.Marshal(map[string]managedAgent{name: spec})
		if err != nil {
			t.Fatal(err)
		}
		return cfg.addManagedAgents(string(raw))
	}
	for _, host := range []string{"127.0.0.1", "internal.apps.example", "host/route.apps.svc", ".apps.svc", "name.apps.svc:8443"} {
		bad := a
		bad.Service = host
		if create(&Config{}, "help-v1", bad) == nil {
			t.Fatalf("accepted %q", host)
		}
	}
	bad := a
	bad.Image = "registry.example/agent:latest"
	if create(&Config{}, "help-v1", bad) == nil {
		t.Fatal("accepted mutable image")
	}
	t.Setenv("AGENTTEAMS_MANAGED_NOCA_TOKEN", token)
	missingCA := managedAgent{Service: "release-agent-noca.apps.svc", Image: a.Image, Model: "backend"}
	if create(&Config{}, "noca", missingCA) == nil {
		t.Fatal("accepted missing TLS credential")
	}
	cfg := Config{}
	if err := create(&cfg, "help-v1", a); err != nil {
		t.Fatal(err)
	}
	if create(&cfg, "help-v1", a) == nil {
		t.Fatal("replaced existing alias")
	}
	target := cfg.Targets["help-v1"]
	if target.URL != "https://release-agent-help-v1.apps.svc/v1/chat/completions" ||
		target.HealthURL != "https://release-agent-help-v1.apps.svc/health" ||
		target.Kind != "managed" || target.client == nil || target.Image != a.Image {
		t.Fatalf("wrong managed target: %+v", target)
	}
	// Only replace test DNS, retaining the image, token and private CA client.
	target.URL = service.URL + "/v1/chat/completions"
	target.HealthURL = service.URL + "/health"
	svc := &Service{httpClient: http.DefaultClient}
	if err := svc.checkTargetHealthy(context.Background(), target); err != nil {
		t.Fatalf("private TLS health check failed: %v", err)
	}
	body, status, err := svc.forwardChat(context.Background(), target, []byte(`{"model":"help-v1","messages":[]}`))
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), "from managed Agent") {
		t.Fatalf("managed chat failed: status=%d err=%v body=%s", status, err, body)
	}
}
