package enterprise

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
)

// MCPProxy executes JSON-RPC MCP requests on behalf of a Worker and enforces
// the configured per-worker tool grants. Workers route their MCP endpoint
// through this proxy (POST /api/v1/enterprise/mcp/{server}/mcp); tools/call is
// denied unless the tool is explicitly granted for that worker, and tools/list
// is filtered to the granted tool set.
func (s *Service) MCPProxy(ctx context.Context, caller *authpkg.CallerIdentity, server, worker string, body []byte) ([]byte, int, error) {
	if caller == nil {
		return nil, http.StatusUnauthorized, errorf(http.StatusUnauthorized, "需要身份认证")
	}
	worker = strings.TrimSpace(worker)
	sharedTeam := ""
	switch caller.Role {
	case authpkg.RoleWorker:
		if worker == "" {
			worker = caller.Username
		}
		if worker != caller.Username {
			return nil, http.StatusForbidden, errorf(http.StatusForbidden, "Worker 只能调用自身授权的工具")
		}
	default:
		if isAdminCaller(caller) {
			if worker == "" {
				return nil, http.StatusBadRequest, errorf(http.StatusBadRequest, "需要指定 Worker")
			}
		} else {
			if worker == "" {
				return nil, http.StatusBadRequest, errorf(http.StatusBadRequest, "需要指定 Worker")
			}
			scope := s.resolveScope(ctx, caller)
			if !s.workerVisible(ctx, scope, worker) {
				return nil, http.StatusForbidden, errorf(http.StatusForbidden, "无权操作该 Agent 的工具授权")
			}
			existing := s.workerExistingVisible(ctx, scope, worker)
			if !existing {
				if !s.workerUsable(ctx, scope, worker) {
					return nil, http.StatusForbidden, errorf(http.StatusForbidden, "共享权限为只读，无法执行该 Agent 的工具调用")
				}
				sharedTeam = scope.SharedWorkerTeam[worker]
			}
		}
	}
	entries, err := s.mcpRegistryEntries(ctx)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "读取 MCP 服务目录失败")
	}
	entry, ok := entries[server]
	if !ok || entry.URL == "" {
		return nil, http.StatusNotFound, errorf(http.StatusNotFound, "MCP 服务不存在")
	}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		return nil, http.StatusBadRequest, errorf(http.StatusBadRequest, "MCP 请求不是有效 JSON")
	}
	allowed, err := s.allowedMCPTools(ctx, server, worker)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	switch rpc.Method {
	case "tools/call":
		var params struct {
			Name string `json:"name"`
		}
		if len(rpc.Params) > 0 {
			_ = json.Unmarshal(rpc.Params, &params)
		}
		tool := strings.TrimSpace(params.Name)
		if tool == "" {
			return nil, http.StatusBadRequest, errorf(http.StatusBadRequest, "缺少工具名称")
		}
		if !allowed[tool] {
			return mcpDeniedResponse(rpc.ID, "工具 "+tool+" 未被授权给 Agent "+worker), http.StatusForbidden, nil
		}
	}
	// Shared-agent usage: a team member executing tools through a team share
	// is metered on the Worker subject with the borrowing team attached, so
	// the quota chain Worker -> Team -> Org applies its strictest rule.
	if sharedTeam != "" && rpc.Method == "tools/call" && s.Quota != nil && s.Quota.Enabled() {
		lease, exceeded, qerr := s.Quota.Acquire(ctx, quota.AcquireRequest{
			Subject:   quota.Subject{Kind: quota.KindWorker, Name: worker},
			Team:      sharedTeam,
			Dimension: quota.DimToolCalls,
			Quantity:  1,
			Source:    "control-plane",
			Ref:       "mcp:" + server + ":" + worker,
			Actor:     callerName(caller),
			Role:      callerRole(caller),
			TTL:       time.Minute,
		})
		if qerr != nil {
			return nil, http.StatusServiceUnavailable, errorf(http.StatusServiceUnavailable, "配额服务暂不可用，请稍后重试")
		}
		if exceeded != nil && exceeded.Hard {
			status := http.StatusTooManyRequests
			if exceeded.Overage == quota.OverageBlock || exceeded.Overage == quota.OverageDegrade {
				status = http.StatusConflict
			}
			return nil, status, exceeded
		}
		if lease != nil {
			defer func() { _ = lease.Release(context.Background()) }()
		}
		respBody, setCookie, err := s.forwardMCP(ctx, entry, body)
		if err != nil {
			return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "MCP 服务调用失败：%v", err)
		}
		if lease != nil {
			if err := lease.Commit(ctx); err != nil {
				return nil, http.StatusServiceUnavailable, errorf(http.StatusServiceUnavailable, "配额记录失败")
			}
			lease = nil
		}
		_ = setCookie
		return respBody, http.StatusOK, nil
	}
	respBody, setCookie, err := s.forwardMCP(ctx, entry, body)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "MCP 服务调用失败：%v", err)
	}
	if rpc.Method == "tools/list" {
		filtered, err := filterMCPToolsResponse(respBody, allowed)
		if err != nil {
			return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "MCP 工具列表响应格式无效")
		}
		respBody = filtered
	}
	_ = setCookie
	return respBody, http.StatusOK, nil
}

func (s *Service) allowedMCPTools(ctx context.Context, server, worker string) (map[string]bool, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, policy := range state.Policies {
		if policy.Server == server && policy.Worker == worker {
			for _, tool := range policy.Tools {
				allowed[tool] = true
			}
		}
	}
	return allowed, nil
}

func mcpDeniedResponse(id json.RawMessage, message string) []byte {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"error": map[string]any{
			"code":    -32003,
			"message": message,
		},
	}
	if len(id) > 0 {
		resp["id"] = json.RawMessage(id)
	}
	raw, _ := json.Marshal(resp)
	return raw
}

func (s *Service) forwardMCP(ctx context.Context, entry mcpRegistryEntry, body []byte) ([]byte, http.Header, error) {
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, entry.URL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range entry.Headers {
		if strings.EqualFold(k, "host") || strings.EqualFold(k, "content-length") {
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.Header, errors.New("MCP 服务返回错误状态 " + resp.Status)
	}
	return data, resp.Header, nil
}

// filterMCPToolsResponse keeps only granted tools in a JSON-RPC tools/list
// response (plain JSON or SSE data lines).
func filterMCPToolsResponse(body []byte, allowed map[string]bool) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty MCP response")
	}
	if trimmed[0] == '{' {
		return rewriteToolsListJSON(trimmed, allowed)
	}
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 2<<20)
	for scanner.Scan() {
		line := scanner.Text()
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
			rewritten, err := rewriteToolsListJSON([]byte(data), allowed)
			if err == nil {
				out.WriteString("data: ")
				out.Write(rewritten)
				out.WriteByte('\n')
				continue
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if out.Len() == 0 {
		return nil, errors.New("invalid MCP response")
	}
	return out.Bytes(), nil
}

func rewriteToolsListJSON(raw []byte, allowed map[string]bool) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	resultRaw, ok := envelope["result"]
	if !ok || len(resultRaw) == 0 {
		return raw, nil
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		return nil, err
	}
	toolsRaw, ok := result["tools"]
	if !ok {
		return raw, nil
	}
	var tools []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(toolsRaw, &tools); err != nil {
		return nil, err
	}
	var rawTools []json.RawMessage
	if err := json.Unmarshal(toolsRaw, &rawTools); err != nil {
		return nil, err
	}
	items := make([]json.RawMessage, 0, len(rawTools))
	for i, tool := range tools {
		if allowed[tool.Name] {
			items = append(items, rawTools[i])
		}
	}
	encodedTools, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	result["tools"] = encodedTools
	encodedResult, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	envelope["result"] = encodedResult
	return json.Marshal(envelope)
}
