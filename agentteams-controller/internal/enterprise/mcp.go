package enterprise

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type policy struct {
	Server   string   `json:"server"`
	Worker   string   `json:"worker"`
	Tools    []string `json:"tools"`
	Binding  string   `json:"binding"`
	Revision string   `json:"revision"`
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func (s *Service) policies(w http.ResponseWriter, r *http.Request) {
	list, err := s.list(r.Context(), "mcp")
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := []policy{}
	for _, obj := range list {
		var p policy
		if json.Unmarshal(obj.Data[documentKey], &p) != nil {
			writeFailure(w, errStore)
			return
		}
		p.Revision = obj.ResourceVersion
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Server+"/"+out[i].Worker < out[j].Server+"/"+out[j].Worker })
	send(w, out)
}

func (s *Service) tools(ctx context.Context, t Target) ([]map[string]any, error) {
	if t.Kind != "mcp" || s.MCPRequest == nil {
		return nil, errors.New("MCP 服务未配置")
	}
	result, err := s.MCPRequest(ctx, t, "tools/list", nil)
	items, ok := result["tools"].([]any)
	if err != nil || !ok {
		return nil, errors.New("无法获取 MCP 工具清单")
	}
	out := []map[string]any{}
	for _, entry := range items {
		tool, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := tool["name"].(string)
		if toolName.MatchString(name) {
			out = append(out, tool)
		}
	}
	return out, nil
}

func (s *Service) discover(w http.ResponseWriter, r *http.Request) {
	tools, err := s.tools(r.Context(), s.Targets[r.PathValue("server")])
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	names := []string{}
	for _, tool := range tools {
		names = append(names, tool["name"].(string))
	}
	sort.Strings(names)
	send(w, slices.Compact(names))
}

func policyID(server, worker string) string { return digest([]string{server, worker})[:32] }

func (s *Service) binding(server string, worker *v1.Worker) (v1.MCPServer, string, error) {
	origin, err := s.gatewayOrigin()
	if !s.UnifiedEntry || err != nil {
		return v1.MCPServer{}, "", errors.New("请先启用 Higress 统一入口")
	}
	// Keep the runtime on its trusted gateway origin. The existing mcporter
	// projection injects the Worker's own consumer key only for this host.
	binding := v1.MCPServer{Name: "ent-" + server, URL: origin + Base + "/mcp/" + server + "/" + worker.Name, Transport: "http"}
	fingerprint := digest([]any{worker.UID, worker.Spec.EffectiveWorkerName(worker.Name), s.Targets[server].URL, binding.URL})
	return binding, fingerprint, nil
}

func (s *Service) setPolicy(w http.ResponseWriter, r *http.Request) {
	server, name := r.PathValue("server"), r.PathValue("worker")
	var req struct {
		Tools    []string `json:"tools"`
		Revision string   `json:"revision"`
	}
	if !input(w, r, &req) {
		return
	}
	if !namePattern.MatchString(server) || len(validation.IsDNS1123Label(name)) != 0 || req.Tools == nil || len(req.Tools) > 256 {
		fail(w, 400, "请指定有效的 MCP、Worker 和工具列表，空数组表示撤销")
		return
	}
	ctx := r.Context()
	var old policy
	obj, err := s.read(ctx, "mcp", policyID(server, name), &old)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if obj.ResourceVersion != req.Revision {
		writeFailure(w, errConflict)
		return
	}
	// Revocation takes effect before runtime cleanup, including when a target
	// has been removed, the Worker is gone or its configuration is stale.
	sort.Strings(req.Tools)
	p := policy{Server: server, Worker: name, Tools: slices.Compact(req.Tools)}
	if len(p.Tools) == 0 {
		if err := s.save(ctx, obj, p); err != nil {
			writeFailure(w, err)
			return
		}
		s.audit(ctx, "mcp_revoke", server, name)
	}
	var worker v1.Worker
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &worker); err != nil || !s.owns(&worker) || worker.UID == "" || !worker.DeletionTimestamp.IsZero() {
		if len(p.Tools) == 0 {
			p.Revision = obj.ResourceVersion
			send(w, p)
			return
		}
		fail(w, 404, "Worker 不存在")
		return
	}
	binding, fingerprint, err := s.binding(server, &worker)
	if err != nil {
		fail(w, 409, err.Error())
		return
	}
	servers := slices.Clone(worker.Spec.McpServers)
	idx := slices.IndexFunc(servers, func(item v1.MCPServer) bool { return item.Name == binding.Name })
	if idx >= 0 && servers[idx].URL != binding.URL {
		fail(w, 409, "同名 MCP 由其他配置管理，已保留原绑定")
		return
	}
	if len(p.Tools) > 0 {
		list, err := s.tools(ctx, s.Targets[server])
		if err != nil {
			fail(w, 502, err.Error())
			return
		}
		for _, name := range p.Tools {
			if !toolName.MatchString(name) || !slices.ContainsFunc(list, func(item map[string]any) bool { return item["name"] == name }) {
				fail(w, 400, "只能授权当前 MCP 清单中的具体工具")
				return
			}
		}
		p.Binding = fingerprint
		if err := s.save(ctx, obj, p); err != nil {
			writeFailure(w, err)
			return
		}
		s.audit(ctx, "mcp_grant", server, name+" "+strings.Join(p.Tools, ","))
		if idx < 0 {
			servers = append(servers, binding)
		}
	} else if idx >= 0 {
		servers = slices.Delete(servers, idx, idx+1)
	}
	if !slices.Equal(servers, worker.Spec.McpServers) {
		worker.Spec.McpServers = servers
		if err := s.Client.Update(ctx, &worker); err != nil {
			fail(w, 409, "工具策略已保存，Worker 配置更新失败，请刷新后重新绑定")
			return
		}
	}
	p.Revision = obj.ResourceVersion
	send(w, p)
}

func (s *Service) authorizedWorker(r *http.Request) (policy, bool) {
	server, name := r.PathValue("server"), r.PathValue("worker")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" || len(r.Header.Values("Authorization")) != 1 || s.WorkerKey == nil || s.Targets[server].Kind != "mcp" || len(validation.IsDNS1123Label(name)) != 0 {
		return policy{}, false
	}
	ctx := r.Context()
	var p policy
	if _, err := s.read(ctx, "mcp", policyID(server, name), &p); err != nil || len(p.Tools) == 0 || p.Server != server || p.Worker != name {
		return policy{}, false
	}
	worker, err := s.getWorker(ctx, name)
	if err != nil || worker.Spec.DesiredState() != "Running" {
		return policy{}, false
	}
	binding, fingerprint, err := s.binding(server, worker)
	if err != nil || p.Binding != fingerprint || !slices.ContainsFunc(worker.Spec.McpServers, func(actual v1.MCPServer) bool { return actual.Name == binding.Name && actual.URL == binding.URL }) {
		return policy{}, false
	}
	key, err := s.WorkerKey(ctx, name)
	return p, err == nil && key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(token)) == 1
}

// This is a stateless Streamable HTTP tool server. Neither caller-supplied
// session IDs nor raw JSON-RPC bodies are forwarded to a privileged upstream.
func (s *Service) callTool(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorizedWorker(r)
	if !ok {
		fail(w, 403, "Worker 身份或 MCP 授权无效")
		return
	}
	var call struct {
		ID      any            `json:"id"`
		JSONRPC string         `json:"jsonrpc"`
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
	}
	if !input(w, r, &call) {
		return
	}
	if call.JSONRPC != "2.0" {
		fail(w, 400, "需要 JSON-RPC 2.0")
		return
	}
	if call.Method == "notifications/initialized" && call.ID == nil {
		w.WriteHeader(202)
		return
	}
	switch call.ID.(type) {
	case string, json.Number:
	default:
		fail(w, 400, "请求编号无效")
		return
	}
	reply := func(result any) { send(w, map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result}) }
	rpcError := func(code int, message string) {
		send(w, map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": map[string]any{"code": code, "message": message}})
	}
	ctx := r.Context()
	target := s.Targets[p.Server]
	switch call.Method {
	case "initialize":
		reply(map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "ent-" + p.Server, "version": "1"}})
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		list, err := s.tools(ctx, target)
		if err != nil {
			rpcError(-32603, "tool discovery failed")
			return
		}
		filtered := []map[string]any{}
		for _, tool := range list {
			if slices.Contains(p.Tools, tool["name"].(string)) {
				filtered = append(filtered, tool)
			}
		}
		reply(map[string]any{"tools": filtered})
	case "tools/call":
		name, _ := call.Params["name"].(string)
		if !slices.Contains(p.Tools, name) {
			s.record(ctx, p.Worker, auth.RoleWorker, "mcp_denied", p.Server, "tool not granted")
			rpcError(-32602, "tool not granted")
			return
		}
		args, ok := call.Params["arguments"].(map[string]any)
		if call.Params["arguments"] != nil && !ok {
			rpcError(-32602, "invalid arguments")
			return
		}
		if args == nil {
			args = map[string]any{}
		}
		result, err := s.MCPRequest(ctx, target, "tools/call", map[string]any{"name": name, "arguments": args})
		if err != nil {
			s.record(ctx, p.Worker, auth.RoleWorker, "mcp_failed", p.Server, name)
			rpcError(-32603, "tool invocation failed")
			return
		}
		s.record(ctx, p.Worker, auth.RoleWorker, "mcp_call", p.Server, name)
		reply(result)
	default:
		rpcError(-32601, "method not available")
	}
}
