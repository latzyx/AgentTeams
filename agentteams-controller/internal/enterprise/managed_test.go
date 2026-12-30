package enterprise

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedAgentUsesPinnedImageAndPrivateTLS(t *testing.T) {
	f := setup(t)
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
			var in chatRequest
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Model != "backend" {
				w.WriteHeader(400)
				return
			}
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
	create := func(name string, spec managedAgent) error {
		raw, err := json.Marshal(map[string]managedAgent{name: spec})
		if err != nil {
			t.Fatal(err)
		}
		return f.svc.Config.addManagedAgents(string(raw))
	}
	for _, host := range []string{"127.0.0.1", "internal.apps.example", "host/route.apps.svc", ".apps.svc", "name.apps.svc:8443"} {
		bad := a
		bad.Service = host
		if create("help-v1", bad) == nil {
			t.Fatalf("accepted %q", host)
		}
	}
	bad := a
	bad.Image = "registry.example/agent:latest"
	if create("help-v1", bad) == nil || create("missing-ca", a) == nil {
		t.Fatal("accepted mutable image or missing TLS credential")
	}
	if err := create("help-v1", a); err != nil {
		t.Fatal(err)
	}
	if create("help-v1", a) == nil {
		t.Fatal("replaced existing alias")
	}
	target := f.svc.Targets["help-v1"]
	if target.URL != "https://release-agent-help-v1.apps.svc/v1/chat/completions" || target.client == nil || target.image != a.Image {
		t.Fatal("wrong managed target")
	}
	// Only replace test DNS, retaining the image, token and private CA client.
	target.URL = service.URL + "/v1/chat/completions"
	target.HealthURL = service.URL + "/health"
	f.svc.Targets["help-v1"] = target
	first := f.mutate("", change{Action: "stage", Version: "v1", Target: "help-v1"})
	if first.Versions[0].Image != a.Image {
		t.Fatal("missing deployed image")
	}
	f.mutate(first.Revision, change{Action: "publish", Version: "v1"})
	if !strings.Contains(f.call("POST", invokePath, "admin", prompt(false), 200).Body.String(), "from managed Agent") {
		t.Fatal("wrong upstream")
	}
	for _, path := range []string{"/resources", "/endpoints"} {
		body := f.call("GET", path, "admin", nil, 200).Body.String()
		if strings.Contains(body, token) || strings.Contains(body, "BEGIN CERTIFICATE") {
			t.Fatal("management response contains private config")
		}
	}
	target.image = "registry.example/agent@sha256:" + strings.Repeat("b", 64)
	f.svc.Targets["help-v1"] = target
	f.call("POST", invokePath, "admin", prompt(false), 503)
}
