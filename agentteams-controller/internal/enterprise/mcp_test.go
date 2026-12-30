package enterprise

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestMCPBindsAndEnforcesExactTools(t *testing.T) {
	f := setup(t)
	s := f.svc
	s.Targets["files"] = Target{Kind: "mcp", URL: "https://files.example.test/mcp", Token: "upstream-secret"}
	const path = "/mcp/files/design"
	const key = "test-worker-gateway-key"
	s.WorkerKey = func(_ context.Context, name string) (string, error) {
		if name != "design" {
			return "", errors.New("unknown worker")
		}
		return key, nil
	}
	calls := 0
	s.MCPRequest = func(ctx context.Context, target Target, method string, params map[string]any) (map[string]any, error) {
		if target.Token != "upstream-secret" {
			t.Fatal("untrusted credential")
		}
		if method == "tools/list" {
			return map[string]any{"tools": []any{map[string]any{"name": "read", "inputSchema": map[string]string{"type": "object"}}, map[string]any{"name": "write"}}}, nil
		}
		if method != "tools/call" || params["name"] != "read" || len(params) != 2 {
			t.Fatalf("policy bypass %+v", params)
		}
		calls++
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}, nil
	}
	worker, err := s.getWorker(t.Context(), "design")
	if err != nil {
		t.Fatal(err)
	}
	worker.Spec.McpServers = []v1.MCPServer{{Name: "existing", URL: "https://elsewhere.example.test"}}
	if err := s.Client.Update(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	call := func(method, name string) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 12, "method": method, "params": map[string]any{"name": name, "arguments": map[string]any{}, "_meta": map[string]any{"ignored": true}}}
	}
	f.call("POST", path, key, call("tools/list", ""), 403)
	f.call("PUT", path, "admin", map[string]any{"tools": []string{"*"}}, 400)
	f.call("PUT", path, "admin", map[string]any{"tools": []string{"missing"}}, 400)
	f.call("PUT", "/mcp/files/other", "admin", map[string]any{"tools": []string{"read"}}, 404)
	p := decode[policy](t, f.call("PUT", path, "admin", map[string]any{"tools": []string{"read", "read"}}, 200))
	if len(p.Tools) != 1 || p.Revision == "" {
		t.Fatal("binding not saved")
	}
	f.call("PUT", path, "admin", map[string]any{"tools": []string{"write"}}, 409)
	worker, err = s.getWorker(t.Context(), "design")
	if err != nil || len(worker.Spec.McpServers) != 2 || worker.Spec.McpServers[1].URL != s.GatewayURL+Base+path {
		t.Fatal("trusted gateway not projected")
	}
	f.call("POST", path, "admin", call("initialize", ""), 403)
	f.call("POST", path, key, call("initialize", ""), 200)
	f.call("POST", path, key, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, 202)
	listed := f.call("POST", path, key, call("tools/list", ""), 200).Body.String()
	if !strings.Contains(listed, `"read"`) || strings.Contains(listed, "write") || strings.Contains(listed, targetSecret) {
		t.Fatalf("bad filtered listing %s", listed)
	}
	for _, name := range []string{"write", "READ", "read.more", ""} {
		if r := f.call("POST", path, key, call("tools/call", name), 200); !strings.Contains(r.Body.String(), `"error"`) {
			t.Fatal("ungranted tool allowed")
		}
	}
	f.call("POST", path, key, []any{call("tools/call", "read"), call("tools/call", "write")}, 400)
	if r := f.call("POST", path, key, call("resources/read", ""), 200); !strings.Contains(r.Body.String(), "-32601") {
		t.Fatal("unrelated method allowed")
	}
	if r := f.call("POST", path, key, call("tools/call", "read"), 200); !strings.Contains(r.Body.String(), "done") || calls != 1 {
		t.Fatal("authorized tool not called exactly once")
	}
	s.Targets["files"] = Target{Kind: "mcp", URL: "https://changed.example/mcp"}
	f.call("POST", path, key, call("tools/call", "read"), 403)
	delete(s.Targets, "files")
	f.call("PUT", path, "admin", map[string]any{"revision": p.Revision, "tools": []string{}}, 200)
	f.call("POST", path, key, call("tools/call", "read"), 403)
	worker, err = s.getWorker(t.Context(), "design")
	if err != nil || len(worker.Spec.McpServers) != 1 || worker.Spec.McpServers[0].Name != "existing" || calls != 1 {
		t.Fatal("incorrect grant cleanup")
	}
}

func TestMCPNeverTakesOverUnmanagedBinding(t *testing.T) {
	f := setup(t)
	worker, err := f.svc.getWorker(t.Context(), "design")
	if err != nil {
		t.Fatal(err)
	}
	worker.Spec.McpServers = []v1.MCPServer{{Name: "ent-files", URL: "https://unmanaged.example.test/mcp"}}
	if err = f.svc.Client.Update(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	f.call("PUT", "/mcp/files/design", "admin", map[string]any{"tools": []string{"read"}}, 409)
	f.svc.UnifiedEntry = false
	f.call("PUT", "/mcp/files/design", "admin", map[string]any{"tools": []string{"read"}}, 409)
}
