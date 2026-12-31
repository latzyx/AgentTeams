package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const workerAPIKeyPrefix = "wa-"

func workerAPIKeyRef(worker string) string { return workerAPIKeyPrefix + worker }

// SaveWorkerAPIKey persists the atw_ invocation key issued by the Higress
// Worker API publication flow so enterprise Endpoint releases can reuse the
// existing published Worker API lane without an operator copying secrets.
func (s *Service) SaveWorkerAPIKey(ctx context.Context, worker, key string) error {
	if s.Secrets == nil || strings.TrimSpace(worker) == "" || strings.TrimSpace(key) == "" {
		return nil
	}
	return s.Secrets.Put(ctx, workerAPIKeyRef(worker), key)
}

// DeleteWorkerAPIKey removes the stored publication key for a Worker.
func (s *Service) DeleteWorkerAPIKey(ctx context.Context, worker string) error {
	if s.Secrets == nil || strings.TrimSpace(worker) == "" {
		return nil
	}
	return s.Secrets.Delete(ctx, workerAPIKeyRef(worker))
}

// WorkerAPIKey returns the stored atw_ invocation key for a published Worker.
func (s *Service) WorkerAPIKey(ctx context.Context, worker string) (string, error) {
	if s.Secrets == nil {
		return "", errors.New("secret storage unavailable")
	}
	return s.Secrets.Get(ctx, workerAPIKeyRef(worker))
}

// GatewayWorkerInvoker forwards chat completions through the configured AI
// gateway using the Worker's published domain and atw_ invocation key. This
// reuses the existing Worker API publication route/consumer/auth chain instead
// of calling the Worker Pod directly.
type GatewayWorkerInvoker struct {
	Client     client.Client
	Namespace  string
	GatewayURL string
	Secrets    SecretStore
	HTTP       *http.Client
}

func (i GatewayWorkerInvoker) Invoke(ctx context.Context, worker, keyRef string, body []byte) ([]byte, int, error) {
	if i.Secrets == nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 密钥存储未配置")
	}
	key, err := i.Secrets.Get(ctx, keyRef)
	if err != nil || key == "" {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "缺少 Worker 调用密钥")
	}
	domain := ""
	if i.Client != nil {
		var w v1beta1.Worker
		if err := i.Client.Get(ctx, client.ObjectKey{Name: worker, Namespace: i.Namespace}, &w); err != nil {
			return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 不存在或无法读取发布信息")
		}
		domain = w.Annotations[v1beta1.WorkerAPIDomain]
	}
	if domain == "" || strings.TrimSpace(i.GatewayURL) == "" {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 未通过网关发布或网关地址未配置")
	}
	target := strings.TrimRight(strings.TrimSpace(i.GatewayURL), "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "网关地址无效")
	}
	req.Host = domain
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	httpClient := i.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 300 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 调用通道不可用：%v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "读取 Worker 响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 返回错误（HTTP %d）", resp.StatusCode)
	}
	if !json.Valid(data) {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 响应格式无效")
	}
	return data, http.StatusOK, nil
}
