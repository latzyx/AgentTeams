package enterprise

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var resourceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

// CloudInfo is the GET /cloud payload: cloud hosting provider plus attached
// enterprise VPCs.
type CloudInfo struct {
	Provider string `json:"provider"`
	Region   string `json:"region"`
	Hosting  string `json:"hosting"`
	VPCs     []VPC  `json:"vpcs"`
}

// VPCRequest is the POST /cloud/vpcs body.
type VPCRequest struct {
	Name   string `json:"name"`
	CIDR   string `json:"cidr"`
	Region string `json:"region"`
}

// RemoteAgentRequest is the POST /remote-agents body.
type RemoteAgentRequest struct {
	Name     string `json:"name"`
	Runtime  string `json:"runtime"`
	Endpoint string `json:"endpoint"`
	Token    string `json:"token"`
	VPCID    string `json:"vpcId"`
}

// ImageRequest is the POST /images body.
type ImageRequest struct {
	Name     string `json:"name"`
	Image    string `json:"image"`
	Digest   string `json:"digest"`
	Endpoint string `json:"endpoint"`
}

// AutoscaleStatus is the GET /autoscale payload.
type AutoscaleStatus struct {
	Policy         AutoscalePolicy `json:"policy"`
	ActiveSessions int             `json:"activeSessions"`
	ActiveRequests int             `json:"activeRequests"`
	Workers        int             `json:"workers"`
	DesiredWorkers int             `json:"desiredWorkers"`
	Applied        bool            `json:"applied,omitempty"`
	Scaled         int             `json:"scaled,omitempty"`
}

// AutoscaleMetrics is the in-flight load snapshot fed to a Scaler.
type AutoscaleMetrics struct {
	ActiveSessions int
	ActiveRequests int
}

// WorkerCounter reports the number of worker replicas currently backing
// enterprise traffic for the /autoscale status. It is observation-only and
// does not execute scaling; Deployments can replace the adapter without
// changing the API contract.
type WorkerCounter interface {
	Workers(ctx context.Context, policy AutoscalePolicy, metrics AutoscaleMetrics) (int, error)
}

// clusterWorkerCounter reports the real Worker resources present in the
// controller namespace (Kubernetes deployment). Note that this counts every
// Worker CR in the namespace, not only enterprise-scaled replicas.
type clusterWorkerCounter struct {
	client    client.Client
	namespace string
}

func (c clusterWorkerCounter) Workers(ctx context.Context, _ AutoscalePolicy, _ AutoscaleMetrics) (int, error) {
	var workers v1beta1.WorkerList
	if err := c.client.List(ctx, &workers, client.InNamespace(c.namespace)); err != nil {
		return 0, err
	}
	return len(workers.Items), nil
}

// localWorkerCounter is the deterministic counter for deployments without a
// Kubernetes client (local embedded stack / tests). It reports the policy
// target immediately (instant convergence), so Workers == DesiredWorkers.
type localWorkerCounter struct{}

func (localWorkerCounter) Workers(_ context.Context, policy AutoscalePolicy, metrics AutoscaleMetrics) (int, error) {
	return desiredWorkers(policy, metrics), nil
}

// CloudProvider is the adapter boundary for cloud hosting/VPC operations.
// The default implementation is mockCloudProvider; a real cloud adapter can
// replace Service.Cloud without changing persisted state or the API contract.
type CloudProvider interface {
	// Info returns the provider name, region and hosting model.
	Info() (provider, region, hosting string)
	// CreateVPC provisions a VPC attachment and returns its record.
	CreateVPC(ctx context.Context, name, cidr, region string) (*VPC, error)
	// DeleteVPC removes a VPC attachment.
	DeleteVPC(ctx context.Context, id string) error
	// Connectivity returns a connectivity probe result for the VPC.
	Connectivity(ctx context.Context, vpc VPC) (map[string]any, error)
}

// mockCloudProvider is the local mock adapter. It reports every attachment
// as connected with zero latency and performs no real network provisioning.
type mockCloudProvider struct{}

func (mockCloudProvider) Info() (string, string, string) { return "mock", "local", "managed" }

func (mockCloudProvider) CreateVPC(_ context.Context, name, cidr, region string) (*VPC, error) {
	return &VPC{
		ID:        "vpc-" + randomHexID(6),
		Name:      name,
		CIDR:      cidr,
		Region:    region,
		Provider:  "mock",
		Status:    "connected",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (mockCloudProvider) DeleteVPC(context.Context, string) error { return nil }

func (mockCloudProvider) Connectivity(_ context.Context, vpc VPC) (map[string]any, error) {
	return map[string]any{
		"id":        vpc.ID,
		"status":    vpc.Status,
		"cidr":      vpc.CIDR,
		"region":    vpc.Region,
		"provider":  vpc.Provider,
		"latencyMs": 0,
	}, nil
}

// mockChatResponseNote: mock chat responses are only returned when
// Config.MockMode is explicitly enabled.

// desiredWorkers computes the policy target replica count:
// clamp(ceil(load / targetConcurrency), minWorkers, maxWorkers) when
// autoscaling is enabled, otherwise minWorkers. load is the larger of live
// sessions and in-flight endpoint requests so both traffic sources count.
func desiredWorkers(policy AutoscalePolicy, metrics AutoscaleMetrics) int {
	minWorkers := policy.MinWorkers
	if minWorkers < 0 {
		minWorkers = 0
	}
	maxWorkers := policy.MaxWorkers
	if maxWorkers < minWorkers {
		maxWorkers = minWorkers
	}
	desired := minWorkers
	if policy.Enabled && policy.TargetConcurrency > 0 {
		load := metrics.ActiveSessions
		if metrics.ActiveRequests > load {
			load = metrics.ActiveRequests
		}
		if load > 0 {
			// Ceiling division written to stay overflow-safe for large
			// targetConcurrency values.
			needed := (load-1)/policy.TargetConcurrency + 1
			if needed < minWorkers {
				needed = minWorkers
			}
			if needed > maxWorkers {
				needed = maxWorkers
			}
			desired = needed
		}
	}
	if desired > maxWorkers {
		desired = maxWorkers
	}
	return desired
}

// CloudInfo returns the cloud hosting and VPC view.
func (s *Service) CloudInfo(ctx context.Context) (*CloudInfo, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	vpcs := state.VPCs
	if vpcs == nil {
		vpcs = []VPC{}
	}
	providerName, region, hosting := "mock", "local", "managed"
	if s.Cloud != nil {
		providerName, region, hosting = s.Cloud.Info()
	}
	return &CloudInfo{Provider: providerName, Region: region, Hosting: hosting, VPCs: vpcs}, nil
}

// CreateVPC registers a VPC attachment through the configured cloud provider
// adapter.
func (s *Service) CreateVPC(ctx context.Context, req VPCRequest) (*VPC, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 64 {
		return nil, errorf(http.StatusBadRequest, "VPC 名称不能为空且不超过 64 个字符")
	}
	cidr := strings.TrimSpace(req.CIDR)
	if cidr == "" {
		cidr = "10.0.0.0/8"
	}
	if _, _, err := validateCIDR(cidr); err != nil {
		return nil, errorf(http.StatusBadRequest, "CIDR 格式无效")
	}
	region := strings.TrimSpace(req.Region)
	if region == "" {
		region = "local"
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	for _, existing := range state.VPCs {
		if strings.EqualFold(existing.Name, name) {
			return nil, errorf(http.StatusConflict, "VPC 名称已存在")
		}
	}
	provider := s.Cloud
	if provider == nil {
		return nil, errorf(http.StatusServiceUnavailable, "云服务适配器未配置")
	}
	vpc, err := provider.CreateVPC(ctx, name, cidr, region)
	if err != nil {
		return nil, err
	}
	state.VPCCounter++
	state.VPCs = append(state.VPCs, *vpc)
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	return vpc, nil
}

// DeleteVPC removes a VPC attachment.
func (s *Service) DeleteVPC(ctx context.Context, id string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	index := -1
	for i := range state.VPCs {
		if state.VPCs[i].ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return errorf(http.StatusNotFound, "VPC 不存在")
	}
	if s.Cloud != nil {
		if err := s.Cloud.DeleteVPC(ctx, id); err != nil {
			return err
		}
	}
	state.VPCs = append(state.VPCs[:index], state.VPCs[index+1:]...)
	return s.saveState(ctx, state)
}

// VPCConnectivity probes the configured cloud provider adapter.
func (s *Service) VPCConnectivity(ctx context.Context, id string) (map[string]any, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	for _, vpc := range state.VPCs {
		if vpc.ID == id {
			if s.Cloud == nil {
				return nil, errorf(http.StatusServiceUnavailable, "云服务适配器未配置")
			}
			return s.Cloud.Connectivity(ctx, vpc)
		}
	}
	return nil, errorf(http.StatusNotFound, "VPC 不存在")
}

// RemoteAgents lists registered remote agents without their credentials.
func (s *Service) RemoteAgents(ctx context.Context) ([]RemoteAgent, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RemoteAgent, 0, len(state.RemoteAgents))
	for _, agent := range state.RemoteAgents {
		agent.Token = ""
		agent.TokenRef = ""
		out = append(out, agent)
	}
	return out, nil
}

// RegisterRemoteAgent adopts an externally hosted agent while keeping its
// original runtime environment.
func (s *Service) RegisterRemoteAgent(ctx context.Context, req RemoteAgentRequest) (*RemoteAgent, error) {
	name := strings.TrimSpace(req.Name)
	if !resourceNamePattern.MatchString(name) {
		return nil, errorf(http.StatusBadRequest, "名称需以小写字母或数字开头，只能含小写字母、数字及连字符")
	}
	endpoint := strings.TrimSpace(req.Endpoint)
	if parsed, err := url.Parse(endpoint); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errorf(http.StatusBadRequest, "Endpoint 需为有效的 http(s) 地址")
	}
	runtime := strings.TrimSpace(req.Runtime)
	if runtime == "" {
		runtime = "external"
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if req.VPCID != "" {
		found := false
		for _, vpc := range state.VPCs {
			if vpc.ID == req.VPCID {
				found = true
				break
			}
		}
		if !found {
			return nil, errorf(http.StatusBadRequest, "VPC 不存在")
		}
	}
	agent := RemoteAgent{
		Name:         name,
		Runtime:      runtime,
		Endpoint:     endpoint,
		VPCID:        req.VPCID,
		KeepRuntime:  true,
		Status:       "registered",
		RegisteredAt: time.Now().UTC().Format(time.RFC3339),
	}
	if token := strings.TrimSpace(req.Token); token != "" {
		ref := "ra-" + name
		if s.Secrets != nil {
			if err := s.Secrets.Put(ctx, ref, token); err != nil {
				return nil, errorf(http.StatusInternalServerError, "保存远程 Agent 凭据失败：%v", err)
			}
			agent.TokenRef = ref
		} else {
			agent.Token = token
		}
	}
	replaced := false
	for i := range state.RemoteAgents {
		if state.RemoteAgents[i].Name == name {
			if agent.TokenRef == "" && state.RemoteAgents[i].TokenRef != "" && req.Token == "" {
				agent.TokenRef = state.RemoteAgents[i].TokenRef
			}
			state.RemoteAgents[i] = agent
			replaced = true
			break
		}
	}
	if !replaced {
		state.RemoteAgents = append(state.RemoteAgents, agent)
	}
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	view := agent
	view.Token = ""
	view.TokenRef = ""
	return &view, nil
}

// DeleteRemoteAgent removes a remote agent registration.
func (s *Service) DeleteRemoteAgent(ctx context.Context, name string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	index := -1
	for i := range state.RemoteAgents {
		if state.RemoteAgents[i].Name == name {
			index = i
			break
		}
	}
	if index < 0 {
		return errorf(http.StatusNotFound, "远程 Agent 不存在")
	}
	if s.Secrets != nil && state.RemoteAgents[index].TokenRef != "" {
		_ = s.Secrets.Delete(ctx, state.RemoteAgents[index].TokenRef)
	}
	state.RemoteAgents = append(state.RemoteAgents[:index], state.RemoteAgents[index+1:]...)
	return s.saveState(ctx, state)
}

// Images lists custom hosted images.
func (s *Service) Images(ctx context.Context) ([]CustomImage, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	if state.Images == nil {
		return []CustomImage{}, nil
	}
	return state.Images, nil
}

// RegisterImage registers a high-code agent custom image target.
func (s *Service) RegisterImage(ctx context.Context, req ImageRequest) (*CustomImage, error) {
	name := strings.TrimSpace(req.Name)
	if !resourceNamePattern.MatchString(name) {
		return nil, errorf(http.StatusBadRequest, "名称需以小写字母或数字开头，只能含小写字母、数字及连字符")
	}
	image := strings.TrimSpace(req.Image)
	if image == "" || len(image) > 512 {
		return nil, errorf(http.StatusBadRequest, "镜像地址不能为空且不超过 512 个字符")
	}
	endpoint := strings.TrimSpace(req.Endpoint)
	if endpoint != "" {
		if parsed, err := url.Parse(endpoint); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, errorf(http.StatusBadRequest, "Endpoint 需为有效的 http(s) 地址")
		}
	}
	digest := strings.TrimSpace(req.Digest)
	if digest == "" {
		if idx := strings.Index(image, "@sha256:"); idx >= 0 {
			digest = image[idx+1:]
		}
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	entry := CustomImage{
		Name:      name,
		Image:     image,
		Digest:    digest,
		Endpoint:  endpoint,
		Status:    "ready",
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	replaced := false
	for i := range state.Images {
		if state.Images[i].Name == name {
			state.Images[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		state.Images = append(state.Images, entry)
	}
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	return &entry, nil
}

// DeleteImage removes a custom image registration.
func (s *Service) DeleteImage(ctx context.Context, name string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	index := -1
	for i := range state.Images {
		if state.Images[i].Name == name {
			index = i
			break
		}
	}
	if index < 0 {
		return errorf(http.StatusNotFound, "自定义镜像不存在")
	}
	state.Images = append(state.Images[:index], state.Images[index+1:]...)
	return s.saveState(ctx, state)
}

// GetAutoscale returns the elasticity policy and a live recommendation.
func (s *Service) GetAutoscale(ctx context.Context) (*AutoscaleStatus, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	return s.autoscaleStatus(ctx, state)
}

// PutAutoscale updates the elasticity policy.
func (s *Service) PutAutoscale(ctx context.Context, policy AutoscalePolicy) (*AutoscaleStatus, error) {
	if policy.MinWorkers < 0 || policy.MaxWorkers < 1 || policy.MaxWorkers < policy.MinWorkers {
		return nil, errorf(http.StatusBadRequest, "Worker 数量范围无效")
	}
	if policy.MaxWorkers > 128 {
		return nil, errorf(http.StatusBadRequest, "最大 Worker 数不超过 128")
	}
	if policy.TargetConcurrency < 1 {
		return nil, errorf(http.StatusBadRequest, "目标并发需大于 0")
	}
	if policy.ScaleIntervalSeconds < 1 {
		policy.ScaleIntervalSeconds = 60
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	state.Autoscale = policy
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	return s.autoscaleStatus(ctx, state)
}

// EvaluateAutoscale computes the desired worker count for the current load,
// reports the counter's current worker count, and applies the target through
// the autoscale executor when the policy is enabled.
func (s *Service) EvaluateAutoscale(ctx context.Context) (*AutoscaleStatus, error) {
	return s.ReconcileAutoscale(ctx)
}

func (s *Service) autoscaleStatus(ctx context.Context, state *State) (*AutoscaleStatus, error) {
	sessions, err := s.ListSessionsContext(ctx)
	if err != nil {
		return nil, err
	}
	activeSessions := len(sessions)
	activeRequests := int(s.activeRequests.Load())
	policy := state.Autoscale
	metrics := AutoscaleMetrics{ActiveSessions: activeSessions, ActiveRequests: activeRequests}
	desired := desiredWorkers(policy, metrics)
	workers := desired
	if s.WorkerCounter != nil {
		current, err := s.WorkerCounter.Workers(ctx, policy, metrics)
		if err != nil {
			return nil, err
		}
		workers = current
	}
	return &AutoscaleStatus{
		Policy:         policy,
		ActiveSessions: activeSessions,
		ActiveRequests: activeRequests,
		Workers:        workers,
		DesiredWorkers: desired,
	}, nil
}
