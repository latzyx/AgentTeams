package enterprise

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const mcpRegistryPrefix = "mcp-servers/"

type mcpRegistryEntry struct {
	Name      string            `json:"name"`
	URL       string            `json:"url"`
	Transport string            `json:"transport"`
	Headers   map[string]string `json:"headers"`
}

func (s *Service) mcpRegistryEntries(ctx context.Context) (map[string]mcpRegistryEntry, error) {
	entries := map[string]mcpRegistryEntry{}
	if s.OSS == nil {
		return entries, nil
	}
	keys, err := s.OSS.ListObjects(ctx, mcpRegistryPrefix)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		base := strings.TrimPrefix(key, mcpRegistryPrefix)
		if !strings.HasSuffix(base, ".json") || base == "" || strings.Contains(base, "/") {
			continue
		}
		name := strings.TrimSuffix(base, ".json")
		if name == "" {
			continue
		}
		raw, err := s.OSS.GetObject(ctx, mcpRegistryPrefix+base)
		if err != nil {
			continue
		}
		var entry mcpRegistryEntry
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}
		if entry.Name == "" {
			entry.Name = name
		}
		entries[entry.Name] = entry
	}
	return entries, nil
}

func (s *Service) mcpServerNames(ctx context.Context) ([]string, error) {
	entries, err := s.mcpRegistryEntries(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// MCPPolicies returns the current per-worker MCP tool grants.
func (s *Service) MCPPolicies(ctx context.Context) ([]ToolPolicy, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ToolPolicy, len(state.Policies))
	copy(out, state.Policies)
	for i := range out {
		if out[i].Tools == nil {
			out[i].Tools = []string{}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server != out[j].Server {
			return out[i].Server < out[j].Server
		}
		return out[i].Worker < out[j].Worker
	})
	return out, nil
}

// MCPTools discovers the tool list exposed by an MCP server.
func (s *Service) MCPTools(ctx context.Context, server string) ([]string, error) {
	entries, err := s.mcpRegistryEntries(ctx)
	if err != nil {
		return nil, err
	}
	entry, ok := entries[server]
	if !ok || entry.URL == "" {
		return nil, errorf(http.StatusNotFound, "MCP 服务不存在")
	}
	tools, err := s.discoverMCPTools(ctx, entry)
	if err != nil {
		return nil, errorf(http.StatusBadGateway, "读取 MCP 工具失败：%v", err)
	}
	return tools, nil
}

// MCPGrant updates one worker's allowed tools for an MCP server.
func (s *Service) MCPGrant(ctx context.Context, server, worker, revision string, tools []string) (*ToolPolicy, error) {
	if server == "" || worker == "" {
		return nil, errorf(http.StatusBadRequest, "服务与 Agent 不能为空")
	}
	entries, err := s.mcpRegistryEntries(ctx)
	if err != nil {
		return nil, err
	}
	entry, ok := entries[server]
	if !ok || entry.URL == "" {
		return nil, errorf(http.StatusNotFound, "MCP 服务不存在")
	}
	if s.client != nil {
		var w v1beta1.Worker
		if err := s.client.Get(ctx, client.ObjectKey{Name: worker, Namespace: s.namespace}, &w); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, errorf(http.StatusNotFound, "Agent 不存在")
			}
			return nil, err
		}
	}
	normalized := uniqueStrings(tools)
	if len(normalized) > 0 {
		available, err := s.discoverMCPTools(ctx, entry)
		if err != nil {
			return nil, errorf(http.StatusBadGateway, "读取 MCP 工具失败：%v", err)
		}
		allowed := map[string]bool{}
		for _, name := range available {
			allowed[name] = true
		}
		for _, name := range normalized {
			if !allowed[name] {
				return nil, errorf(http.StatusBadRequest, "工具 %s 不存在", name)
			}
		}
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	index := -1
	for i := range state.Policies {
		if state.Policies[i].Server == server && state.Policies[i].Worker == worker {
			index = i
			break
		}
	}
	if index < 0 {
		if revision != "" {
			return nil, errorf(http.StatusConflict, "授权已变化，请刷新")
		}
	} else if state.Policies[index].Revision != revision {
		return nil, errorf(http.StatusConflict, "授权已变化，请刷新")
	}
	policy := ToolPolicy{
		Server:   server,
		Worker:   worker,
		Tools:    normalized,
		Revision: randomHexID(8),
	}
	if normalized == nil {
		policy.Tools = []string{}
	}
	if index < 0 {
		state.Policies = append(state.Policies, policy)
	} else {
		state.Policies[index] = policy
	}
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &policy, nil
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return []string{}
	}
	return out
}

// discoverMCPTools calls MCP JSON-RPC tools/list over Streamable HTTP.
func (s *Service) discoverMCPTools(ctx context.Context, entry mcpRegistryEntry) ([]string, error) {
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 10; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      page + 1,
			"method":  "tools/list",
			"params":  params,
		})
		requestCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, entry.URL, bytes.NewReader(payload))
		if err != nil {
			cancel()
			return nil, err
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
			cancel()
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, errors.New("MCP 服务返回错误状态 " + resp.Status)
		}
		result, err := parseMCPResult(body)
		if err != nil {
			return nil, err
		}
		var listing struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(result, &listing); err != nil {
			return nil, errors.New("MCP 工具列表格式无效")
		}
		for _, tool := range listing.Tools {
			if tool.Name != "" {
				seen[tool.Name] = true
			}
		}
		if listing.NextCursor == "" || listing.NextCursor == cursor {
			break
		}
		cursor = listing.NextCursor
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func parseMCPResult(body []byte) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("empty MCP response")
	}
	parse := func(raw []byte) (json.RawMessage, bool) {
		var envelope struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &envelope) != nil {
			return nil, false
		}
		if envelope.Error != nil {
			return nil, false
		}
		if len(envelope.Result) == 0 {
			return nil, false
		}
		return envelope.Result, true
	}
	if trimmed[0] == '{' {
		if result, ok := parse(trimmed); ok {
			return result, nil
		}
		return nil, errors.New("MCP 返回错误")
	}
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 2<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if result, ok := parse([]byte(data)); ok {
			return result, nil
		}
	}
	return nil, errors.New("MCP 响应格式无效")
}
