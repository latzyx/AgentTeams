package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
)

func TestEnterpriseControllerRoutesAreOptIn(t *testing.T) {
	off, k := etagRouteServer(t)
	if got := etagDo(t, off, enterprise.Base+"/console/", ""); got.Code != 404 {
		t.Fatalf("enterprise enabled by default %d", got.Code)
	}
	mw := auth.NewMiddleware(&callerScopedAuth{}, nil, auth.NewAuthorizer(), k, "default")
	on := NewHTTPServer(":0", ServerDeps{Client: k, Namespace: "default", AuthMw: mw, Enterprise: &enterprise.Config{Origin: "https://portal.example.test"}})
	for _, test := range []struct {
		route, token string
		status       int
	}{
		{"/console/", "", 200}, {"/console/app.js", "", 200}, {"/options", "", 200},
		{"/resources", "sa-token", 200}, {"/resources", "l2-token", 403}, {"/resources", "ates_bad-token", 401},
		{"/resources", "", 401}, {"/wecom/login", "", 503},
	} {
		r := etagDoToken(t, on, enterprise.Base+test.route, test.token, "")
		if r.Code != test.status {
			t.Fatalf("GET %s returned %d, expected %d", test.route, r.Code, test.status)
		}
	}
	if got := etagDoToken(t, on, "/api/v1/workers", "ates_invalid", ""); got.Code != 401 {
		t.Fatal("invalid session not denied on existing API")
	}
	if got := etagDo(t, on, "/api/v1/workers", ""); got.Code != 200 {
		t.Fatal("existing authentication stopped working")
	}
}

func TestEnterpriseMCPBridgeIsolatedSessionAndRedaction(t *testing.T) {
	const secret = "test-secret-123"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     int
			Method string
			Params map[string]any
		}
		if r.Header.Get("Authorization") != "Bearer "+secret || json.NewDecoder(r.Body).Decode(&msg) != nil {
			t.Error("invalid MCP request")
			w.WriteHeader(400)
			return
		}
		if msg.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "server-session" {
			t.Error("upstream session was lost")
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "server-session")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"serverInfo":{"name":"mock"},"protocolVersion":"2025-03-26"}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}}`, msg.ID)
		case "tools/call":
			if msg.Params["name"] != "read" {
				t.Error("wrong tool")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"value %s\"}]}}\n\n", msg.ID, secret)
		default:
			t.Error("unexpected operation")
		}
	}))
	defer upstream.Close()
	target := enterprise.Target{URL: upstream.URL, Kind: "mcp", Token: secret}
	result, err := enterpriseMCPRequest(t.Context(), target, "tools/call", map[string]any{"name": "read", "arguments": map[string]any{}})
	raw, _ := json.Marshal(result)
	if err != nil || strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "value") {
		t.Fatalf("redaction or forwarding error: %v", err)
	}
	if _, err := enterpriseMCPRequest(t.Context(), target, "tools/call", map[string]any{"name": "not-listed"}); err == nil {
		t.Fatal("called an unlisted tool")
	}
}
