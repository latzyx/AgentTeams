package server

import (
	"context"
	"errors"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/controller/humanidentity"
	_ "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/controller/humanidentity/externalsso"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
)

func newEnterpriseService(deps ServerDeps, events *audit.Client) *enterprise.Service {
	d := enterprise.Dependencies{
		Client: deps.Client, Reader: deps.APIReader, Namespace: deps.Namespace, Controller: deps.ControllerName,
		GatewayURL: deps.GatewayURL, MatrixURL: deps.MatrixConfig.ServerURL, UnifiedEntry: deps.UnifiedEntry, Audit: events, MCPRequest: enterpriseMCPRequest,
	}
	if deps.Provisioner != nil {
		d.WorkerKey = deps.Provisioner.WorkerGatewayKey
		d.MatrixToken = func(ctx context.Context, h *v1.Human) (string, error) {
			resolved, err := humanidentity.ResolveHuman(&h.Spec, h.Name, humanidentity.Deps{Provisioner: deps.Provisioner})
			if err != nil || resolved.Source.Key() != humanidentity.KeyExternalSSO || resolved.MatrixUserID != h.Status.MatrixUserID {
				return "", errors.New("enterprise Matrix identity mismatch")
			}
			return resolved.Source.EnsureUserToken(ctx, &h.Spec, &h.Status, h.Name)
		}
	}
	if hg, ok := deps.Gateway.(*gateway.HigressClient); ok && hg != nil && deps.KubeMode == "embedded" {
		d.WorkerReady = func(ctx context.Context, worker, domain string) error {
			status, err := hg.WorkerAPIStatus(ctx, worker, domain)
			if err != nil || !status.Enabled || status.PendingKey {
				return errors.New("worker publication is not ready")
			}
			return nil
		}
	}
	return enterprise.New(*deps.Enterprise, d)
}

func (s *HTTPServer) RunEnterprise(ctx context.Context) error {
	if s.enterprise == nil {
		return nil
	}
	return s.enterprise.Run(ctx)
}

// Use the existing bounded MCP transport, including its JSON/SSE parser,
// initialization, pagination, live tool check and credential redaction.
func enterpriseMCPRequest(ctx context.Context, t enterprise.Target, method string, params map[string]any) (map[string]any, error) {
	record := &managedMCP{URL: t.URL, Transport: "http"}
	record.Probe.Key = t.Token
	record.Connection.Timeout = int((25 * time.Second).Milliseconds())
	tool, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]any)
	if (method != "tools/list" || tool != "") && (method != "tools/call" || tool == "") {
		return nil, errors.New("invalid MCP operation")
	}
	result := verifyMCP(ctx, record, tool, args)
	if method == "tools/list" && result["success"] == true {
		return map[string]any{"tools": result["tools"]}, nil
	}
	if method == "tools/call" {
		if call, ok := result["result"].(map[string]any); ok {
			return call, nil
		}
	}
	return nil, errors.New("upstream MCP operation failed")
}
