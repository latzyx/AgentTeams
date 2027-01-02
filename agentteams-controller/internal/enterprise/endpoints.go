package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var endpointNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)

// EndpointRequest is the POST /endpoints/{name} body shared by all actions.
type EndpointRequest struct {
	Action        string `json:"action"`
	Revision      string `json:"revision"`
	Version       string `json:"version"`
	KeyID         string `json:"keyId"`
	Worker        string `json:"worker"`
	Target        string `json:"target"`
	Note          string `json:"note"`
	WorkerKey     string `json:"workerKey"`
	MaxConcurrent *int   `json:"maxConcurrent"`
	Departments   *[]int `json:"departments"`
	Label         string `json:"label"`
	ExpiresInDays int    `json:"expiresInDays"`
}

func isAdminCaller(caller *authpkg.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	return caller.Role == authpkg.RoleAdmin || caller.HumanPermissionLevel == 1
}

func endpointView(ep *Endpoint) Endpoint {
	out := *ep
	out.Versions = make([]EndpointVersion, len(ep.Versions))
	copy(out.Versions, ep.Versions)
	for i := range out.Versions {
		out.Versions[i].WorkerKeyRef = ""
	}
	out.Keys = make([]EndpointKey, len(ep.Keys))
	for i, k := range ep.Keys {
		k.Hash = ""
		out.Keys[i] = k
	}
	if out.Keys == nil {
		out.Keys = []EndpointKey{}
	}
	if out.Versions == nil {
		out.Versions = []EndpointVersion{}
	}
	return out
}

// ListEndpoints returns all endpoints for administrators; other callers see
// only enabled endpoints granted to their primary department.
func (s *Service) ListEndpoints(ctx context.Context, caller *authpkg.CallerIdentity) ([]Endpoint, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	admin := isAdminCaller(caller)
	departmentID := 0
	if !admin && caller != nil {
		for _, m := range state.Members {
			if m.Human == caller.Username && m.Active {
				departmentID = m.DepartmentID
				break
			}
		}
	}
	scope := s.resolveScope(ctx, caller)
	names := make([]string, 0, len(state.Endpoints))
	for name := range state.Endpoints {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Endpoint, 0, len(names))
	for _, name := range names {
		ep := state.Endpoints[name]
		if ep == nil {
			continue
		}
		if !admin {
			allowed := departmentID != 0 && ep.Enabled && containsInt(ep.Departments, departmentID)
			// Additive enterprise agent team sharing: members of a team
			// granted "use" on the agent behind the active release can see
			// the service in their endpoint list.
			if !allowed && ep.Enabled {
				if version, ok := findVersion(ep, ep.Active); ok {
					if version.Worker != "" && scope.SharedWorkerPerm[version.Worker] == SharePermissionUse {
						allowed = true
					} else if version.Target != "" && scope.SharedManagedPerm[version.Target] == SharePermissionUse && s.managedAgentExists(state, version.Target) {
						allowed = true
					}
				}
			}
			if !allowed {
				continue
			}
		}
		out = append(out, endpointView(ep))
	}
	return out, nil
}

func containsInt(values []int, target int) bool {
	for _, v := range values {
		if v == target {
			return true
		}
	}
	return false
}

// MutateEndpoint applies one release/access/key action.
func (s *Service) MutateEndpoint(ctx context.Context, name string, req EndpointRequest) (map[string]any, error) {
	if !endpointNamePattern.MatchString(name) {
		return nil, errorf(http.StatusBadRequest, "名称需以小写字母开头，只能含小写字母、数字及连字符")
	}
	// Health probes can take up to several seconds against an unresponsive
	// target. Run them before acquiring stateMu so unrelated state operations
	// are not blocked; the state revision is re-validated under the lock
	// before the publish/rollback commits.
	var preflightHealth endpointHealthSnapshot
	if req.Action == "publish" || req.Action == "rollback" {
		snap, err := s.preflightEndpointHealth(ctx, name, req)
		if err != nil {
			return nil, err
		}
		preflightHealth = snap
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	ep := state.Endpoints[name]
	now := time.Now().UTC().Format(time.RFC3339)
	bump := func() {
		if ep != nil {
			ep.Revision = "rev-" + randomHexID(6)
		}
	}

	switch req.Action {
	case "stage":
		if ep == nil {
			if req.Revision != "" {
				return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
			}
			ep = &Endpoint{Name: name, MaxConcurrent: 8, Versions: []EndpointVersion{}, Revision: "rev-" + randomHexID(6)}
			state.Endpoints[name] = ep
		} else if req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		version := strings.TrimSpace(req.Version)
		if version == "" || len(version) > 64 {
			return nil, errorf(http.StatusBadRequest, "版本号不能为空且不超过 64 个字符")
		}
		for _, existing := range ep.Versions {
			if existing.Version == version {
				return nil, errorf(http.StatusConflict, "版本号已存在")
			}
		}
		entry := EndpointVersion{Version: version, Note: strings.TrimSpace(req.Note), CreatedAt: now}
		if len(entry.Note) > 500 {
			return nil, errorf(http.StatusBadRequest, "发布说明不超过 500 个字符")
		}
		switch {
		case req.Worker != "":
			if err := s.requireK8sClient(); err != nil {
				return nil, err
			}
			var worker v1beta1.Worker
			if err := s.client.Get(ctx, client.ObjectKey{Name: req.Worker, Namespace: s.namespace}, &worker); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, errorf(http.StatusBadRequest, "Worker 不存在")
				}
				return nil, err
			}
			if worker.Annotations[v1beta1.WorkerAPIDomain] == "" {
				return nil, errorf(http.StatusBadRequest, "Worker 尚未开启 API 发布")
			}
			key := strings.TrimSpace(req.WorkerKey)
			if key == "" {
				// Reuse the atw_ invocation key issued by the Worker API
				// publication flow when available.
				if stored, err := s.WorkerAPIKey(ctx, req.Worker); err == nil && strings.TrimSpace(stored) != "" {
					key = strings.TrimSpace(stored)
				}
			}
			if key == "" {
				return nil, errorf(http.StatusBadRequest, "请提供 Worker API 调用密钥，或先在该 Worker 的 API 发布页启用/轮换以生成可复用的 atw_ 调用密钥")
			}
			ref := "wk-" + randomHexID(12)
			if err := s.Secrets.Put(ctx, ref, key); err != nil {
				return nil, errorf(http.StatusInternalServerError, "保存 Worker 调用密钥失败：%v", err)
			}
			entry.Worker = req.Worker
			entry.WorkerKeyRef = ref
		case req.Target != "":
			target, err := s.findTarget(ctx, state, req.Target)
			if err != nil {
				return nil, err
			}
			if target.Kind != "remote" && target.Kind != "managed" {
				return nil, errorf(http.StatusBadRequest, "部署目标不可用")
			}
			entry.Target = req.Target
			if target.Kind == "managed" {
				entry.Image = target.Image
			}
		default:
			return nil, errorf(http.StatusBadRequest, "请选择部署目标")
		}
		ep.Versions = append(ep.Versions, entry)
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil

	case "publish", "rollback":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		var version string
		if req.Action == "publish" {
			version = req.Version
		} else {
			version = ep.Previous
		}
		if version == "" {
			return nil, errorf(http.StatusBadRequest, "没有可发布的版本")
		}
		entry, ok := findVersion(ep, version)
		if !ok {
			return nil, errorf(http.StatusBadRequest, "版本不存在")
		}
		currentHealth, err := s.versionHealthSpec(ctx, state, entry)
		if err != nil {
			return nil, err
		}
		if currentHealth != preflightHealth {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		if ep.Active != "" && ep.Active != version {
			ep.Previous = ep.Active
		}
		ep.Active = version
		ep.Enabled = true
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil

	case "disable":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		ep.Enabled = false
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil

	case "worker-key":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		found := false
		for i := range ep.Versions {
			if ep.Versions[i].Version == req.Version {
				if ep.Versions[i].Worker == "" {
					return nil, errorf(http.StatusBadRequest, "该版本未指向 Worker")
				}
				if strings.TrimSpace(req.WorkerKey) == "" {
					return nil, errorf(http.StatusBadRequest, "请提供 Worker API 调用密钥")
				}
				key := strings.TrimSpace(req.WorkerKey)
				ref := ep.Versions[i].WorkerKeyRef
				if ref == "" {
					ref = "wk-" + randomHexID(12)
				}
				if err := s.Secrets.Put(ctx, ref, key); err != nil {
					return nil, errorf(http.StatusInternalServerError, "保存 Worker 调用密钥失败：%v", err)
				}
				ep.Versions[i].WorkerKeyRef = ref
				found = true
				break
			}
		}
		if !found {
			return nil, errorf(http.StatusBadRequest, "版本不存在")
		}
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil

	case "access":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		if req.MaxConcurrent == nil || *req.MaxConcurrent < 1 || *req.MaxConcurrent > 256 {
			return nil, errorf(http.StatusBadRequest, "并发上限需在 1 到 256 之间")
		}
		departments := []int{}
		if req.Departments != nil {
			departments = append(departments, (*req.Departments)...)
		}
		for _, id := range departments {
			if !departmentExists(state.Departments, id) {
				return nil, errorf(http.StatusBadRequest, "部门不存在")
			}
		}
		ep.MaxConcurrent = *req.MaxConcurrent
		ep.Departments = departments
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil

	case "key-create":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision == "" || req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		label := strings.TrimSpace(req.Label)
		if label == "" || len(label) > 100 {
			return nil, errorf(http.StatusBadRequest, "用途不能为空且不超过 100 个字符")
		}
		if req.ExpiresInDays < 1 || req.ExpiresInDays > 365 {
			return nil, errorf(http.StatusBadRequest, "有效天数需在 1 到 365 之间")
		}
		raw := NewSecretToken("atk_")
		id := randomHexID(6)
		expires := time.Now().UTC().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour).Format(time.RFC3339)
		ep.Keys = append(ep.Keys, EndpointKey{ID: id, Label: label, Expires: expires, Hash: hashToken(raw)})
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"apiKey": raw, "revision": ep.Revision}, nil

	case "key-revoke":
		if ep == nil {
			return nil, errorf(http.StatusNotFound, "Endpoint 不存在")
		}
		if req.Revision == "" || req.Revision != ep.Revision {
			return nil, errorf(http.StatusConflict, "配置已变化，请刷新")
		}
		index := -1
		for i := range ep.Keys {
			if ep.Keys[i].ID == req.KeyID {
				index = i
				break
			}
		}
		if index < 0 {
			return nil, errorf(http.StatusNotFound, "调用密钥不存在")
		}
		ep.Keys = append(ep.Keys[:index], ep.Keys[index+1:]...)
		bump()
		if err := s.saveState(ctx, state); err != nil {
			return nil, err
		}
		return map[string]any{"revision": ep.Revision}, nil
	}
	return nil, errorf(http.StatusBadRequest, "不支持的操作")
}

func findVersion(ep *Endpoint, version string) (EndpointVersion, bool) {
	for _, v := range ep.Versions {
		if v.Version == version {
			return v, true
		}
	}
	return EndpointVersion{}, false
}

func departmentExists(departments []Department, id int) bool {
	for _, d := range departments {
		if d.ID == id {
			return true
		}
	}
	return false
}

// endpointHealthSnapshot captures the deployment target a health probe ran
// against so the commit under stateMu can detect target changes that happened
// while the probe was running.
type endpointHealthSnapshot struct {
	Worker    string
	Target    string
	TargetURL string
}

// versionHealthSpec resolves the deployment target identity of a release
// version without performing any network probe.
func (s *Service) versionHealthSpec(ctx context.Context, state *State, version EndpointVersion) (endpointHealthSnapshot, error) {
	switch {
	case version.Worker != "":
		return endpointHealthSnapshot{Worker: version.Worker}, nil
	case version.Target != "":
		target, err := s.findTarget(ctx, state, version.Target)
		if err != nil {
			return endpointHealthSnapshot{}, err
		}
		return endpointHealthSnapshot{Target: version.Target, TargetURL: target.URL}, nil
	default:
		return endpointHealthSnapshot{}, errorf(http.StatusBadRequest, "版本未绑定部署目标")
	}
}

// preflightEndpointHealth validates the publish/rollback request against a
// lock-free state snapshot and runs the health probe outside stateMu.
func (s *Service) preflightEndpointHealth(ctx context.Context, name string, req EndpointRequest) (endpointHealthSnapshot, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return endpointHealthSnapshot{}, err
	}
	ep := state.Endpoints[name]
	if ep == nil {
		return endpointHealthSnapshot{}, errorf(http.StatusNotFound, "Endpoint 不存在")
	}
	if req.Revision != ep.Revision {
		return endpointHealthSnapshot{}, errorf(http.StatusConflict, "配置已变化，请刷新")
	}
	version := req.Version
	if req.Action == "rollback" {
		version = ep.Previous
	}
	if version == "" {
		return endpointHealthSnapshot{}, errorf(http.StatusBadRequest, "没有可发布的版本")
	}
	entry, ok := findVersion(ep, version)
	if !ok {
		return endpointHealthSnapshot{}, errorf(http.StatusBadRequest, "版本不存在")
	}
	snap, err := s.versionHealthSpec(ctx, state, entry)
	if err != nil {
		return endpointHealthSnapshot{}, err
	}
	switch {
	case snap.Worker != "":
		if err := s.requireK8sClient(); err != nil {
			return snap, err
		}
		var worker v1beta1.Worker
		if err := s.client.Get(ctx, client.ObjectKey{Name: snap.Worker, Namespace: s.namespace}, &worker); err != nil {
			if apierrors.IsNotFound(err) {
				return snap, errorf(http.StatusBadRequest, "Worker 不存在")
			}
			return snap, err
		}
		if entry.WorkerKeyRef == "" {
			return snap, errorf(http.StatusBadRequest, "缺少 Worker API 调用密钥")
		}
		if s.WorkerEndpoint != nil {
			if _, err := s.WorkerEndpoint(ctx, snap.Worker); err != nil {
				return snap, errorf(http.StatusBadRequest, "Worker 健康检查未通过")
			}
		}
	case entry.Target != "" && snap.TargetURL != "":
		target, err := s.findTarget(ctx, state, snap.Target)
		if err != nil {
			return snap, err
		}
		if err := s.checkTargetHealthy(ctx, target); err != nil {
			return snap, errorf(http.StatusBadRequest, "部署目标健康检查未通过：%v", err)
		}
	}
	return snap, nil
}

func (s *Service) requireK8sClient() error {
	if s.client == nil {
		return errorf(http.StatusServiceUnavailable, "集群客户端不可用")
	}
	return nil
}

// checkTargetHealthy probes a remote/managed target URL with a short bounded
// timeout. Any reachable HTTP response below 500 (including 401/404/405 from
// servers that only implement POST chat completions) passes; connection
// errors, timeouts and 5xx responses fail the publish preflight.
func (s *Service) checkTargetHealthy(ctx context.Context, target TargetConfig) error {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	url := target.HealthURL
	if url == "" {
		url = target.URL
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+target.Token)
	}
	client := target.client
	if client == nil {
		client = s.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 500 {
		return fmt.Errorf("目标返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// findTarget resolves the deployment target metadata from configuration and
// runtime-registered remote agents / images.
func (s *Service) findTarget(ctx context.Context, state *State, name string) (TargetConfig, error) {
	if target, ok := s.cfg.Targets[name]; ok && (target.Kind == "remote" || target.Kind == "managed") {
		return target, nil
	}
	for _, agent := range state.RemoteAgents {
		if agent.Name == name {
			token := agent.Token
			if token == "" && agent.TokenRef != "" && s.Secrets != nil {
				if value, err := s.Secrets.Get(ctx, agent.TokenRef); err == nil {
					token = value
				}
			}
			return TargetConfig{Kind: "remote", URL: agent.Endpoint, Token: token, VPC: agent.VPCID}, nil
		}
	}
	for _, image := range state.Images {
		if image.Name == name {
			imageRef := ""
			if ref, ok := s.cfg.Targets[name]; ok {
				imageRef = ref.Image
				if ref.URL != "" {
					return TargetConfig{Kind: "managed", URL: ref.URL, Token: ref.Token, Image: firstNonEmpty(ref.Image, image.Image), VPC: ref.VPC}, nil
				}
			}
			return TargetConfig{Kind: "managed", URL: image.Endpoint, Image: firstNonEmpty(imageRef, image.Image)}, nil
		}
	}
	if _, ok := s.cfg.Targets[name]; ok {
		return TargetConfig{}, errorf(http.StatusBadRequest, "部署目标不可用")
	}
	return TargetConfig{}, errorf(http.StatusBadRequest, "部署目标不存在")
}

// ---------- Chat completions ----------

// acquireEndpointSlot tracks in-flight requests on this Service instance;
// a local limit change must not forget requests already admitted. Unified
// quotas separately enforce configured shared policy limits.
func (s *Service) acquireEndpointSlot(name string, limit int) (func(), bool) {
	if limit < 1 {
		limit = 1
	}
	if limit > 256 {
		limit = 256
	}
	s.semMu.Lock()
	if s.semMap == nil {
		s.semMap = map[string]int{}
	}
	if s.semMap[name] >= limit {
		s.semMu.Unlock()
		return nil, false
	}
	s.semMap[name]++
	s.activeRequests.Add(1)
	s.semMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.semMu.Lock()
			s.semMap[name]--
			if s.semMap[name] == 0 {
				delete(s.semMap, name)
			}
			s.activeRequests.Add(-1)
			s.semMu.Unlock()
		})
	}, true
}

// ChatCompletions serves POST /endpoints/{name}/v1/chat/completions.
func (s *Service) ChatCompletions(ctx context.Context, name string, body []byte, caller *authpkg.CallerIdentity) (out []byte, outStatus int, outErr error) {
	if caller == nil {
		return nil, http.StatusUnauthorized, errorf(http.StatusUnauthorized, "需要身份认证")
	}
	if !json.Valid(body) {
		return nil, http.StatusBadRequest, errorf(http.StatusBadRequest, "请求体不是有效 JSON")
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	ep := state.Endpoints[name]
	if ep == nil {
		return nil, http.StatusNotFound, errorf(http.StatusNotFound, "Endpoint 不存在")
	}
	admin := isAdminCaller(caller)
	authorized := false
	// borrowedTeam is set when authorization comes only from an enterprise
	// agent share granted to one of the caller's teams. Shared usage is then
	// metered against that team (quota chain Endpoint -> Team -> Org).
	borrowedTeam := ""
	if caller.Role == RoleEndpointKey {
		if caller.EndpointName != "" && caller.EndpointName != name {
			return nil, http.StatusForbidden, errorf(http.StatusForbidden, "Endpoint 调用密钥不属于该服务")
		}
		for _, key := range ep.Keys {
			if key.ID == caller.Username {
				authorized = true
				break
			}
		}
	} else if admin {
		authorized = true
	} else {
		for _, m := range state.Members {
			if m.Human == caller.Username && m.Active && containsInt(ep.Departments, m.DepartmentID) {
				authorized = true
				break
			}
		}
		if !authorized {
			// Additive overlay: a team member may call an enabled service
			// whose active release targets an enterprise agent shared with
			// their team with "use" permission.
			if version, ok := findVersion(ep, ep.Active); ok {
				scope := s.resolveScope(ctx, caller)
				if version.Worker != "" {
					if perm, team := scope.SharedWorkerPerm[version.Worker], scope.SharedWorkerTeam[version.Worker]; perm == SharePermissionUse && team != "" {
						authorized = true
						borrowedTeam = team
					}
				} else if version.Target != "" {
					if perm, team := scope.SharedManagedPerm[version.Target], scope.SharedManagedTeam[version.Target]; perm == SharePermissionUse && team != "" && s.managedAgentExists(state, version.Target) {
						authorized = true
						borrowedTeam = team
					}
				}
			}
		}
	}
	if !authorized {
		return nil, http.StatusForbidden, errorf(http.StatusForbidden, "无权访问该服务")
	}
	if !ep.Enabled {
		return nil, http.StatusServiceUnavailable, errorf(http.StatusServiceUnavailable, "服务已下线")
	}
	version, ok := findVersion(ep, ep.Active)
	if !ok {
		return nil, http.StatusServiceUnavailable, errorf(http.StatusServiceUnavailable, "服务尚未发布")
	}

	// Endpoint invocation quota: concurrency reservation + invocation metering.
	if s.Quota != nil && s.Quota.Enabled() {
		subject := quota.Subject{Kind: quota.KindEndpoint, Name: name}
		lease, exceeded, qerr := s.Quota.Acquire(ctx, quota.AcquireRequest{
			Subject:   subject,
			Team:      borrowedTeam,
			Dimension: quota.DimEndpointRequests,
			Quantity:  1,
			Source:    "control-plane",
			Ref:       "endpoint:" + name,
			Actor:     callerName(caller),
			Role:      callerRole(caller),
			TTL:       10 * time.Minute,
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
		defer func() {
			if outErr == nil && outStatus >= 200 && outStatus < 300 {
				_, _, _ = s.Quota.Record(context.Background(), quota.RecordRequest{
					Subject:   subject,
					Team:      borrowedTeam,
					Dimension: quota.DimEndpointInvocations,
					Quantity:  1,
					Source:    "control-plane",
					Ref:       "endpoint:" + name,
					Actor:     callerName(caller),
					Role:      callerRole(caller),
				})
			}
		}()
	}

	maxConcurrent := ep.MaxConcurrent
	release, acquired := s.acquireEndpointSlot(name, maxConcurrent)
	if !acquired {
		return nil, http.StatusTooManyRequests, errorf(http.StatusTooManyRequests, "并发请求已达上限")
	}
	defer release()

	switch {
	case version.Worker != "":
		if version.WorkerKeyRef == "" {
			return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "缺少 Worker 调用密钥")
		}
		return s.invokeWorker(ctx, version.Worker, version.WorkerKeyRef, body)
	case version.Target != "":
		target, err := s.findTarget(ctx, state, version.Target)
		if err != nil {
			return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "部署目标不可用")
		}
		if target.URL == "" {
			if !s.cfg.MockMode {
				return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "部署目标未配置调用地址")
			}
			return mockChatResponse(name, version.Version, body), http.StatusOK, nil
		}
		return s.forwardChat(ctx, target, body)
	default:
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "版本未绑定部署目标")
	}
}

// WorkerInvoker forwards a chat-completions request to a published Worker.
// It is a replaceable adapter so deployments can route through the Higress
// Worker API gateway instead of the controller's direct Worker HTTP adapter.
type WorkerInvoker interface {
	Invoke(ctx context.Context, worker, keyRef string, body []byte) ([]byte, int, error)
}

// HTTPWorkerInvoker is the default direct Worker adapter: it resolves the
// Worker endpoint (controller-local Pod IP listener), reads the invocation
// key from SecretStore, and POSTs the request body.
type HTTPWorkerInvoker struct {
	ResolveEndpoint func(ctx context.Context, worker string) (string, error)
	Secrets         SecretStore
	HTTP            *http.Client
}

func (i HTTPWorkerInvoker) Invoke(ctx context.Context, worker, keyRef string, body []byte) ([]byte, int, error) {
	if i.ResolveEndpoint == nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 调用通道未配置")
	}
	if i.Secrets == nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "Worker 密钥存储未配置")
	}
	key, err := i.Secrets.Get(ctx, keyRef)
	if err != nil || key == "" {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "缺少 Worker 调用密钥")
	}
	url, err := i.ResolveEndpoint(ctx, worker)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "无法连接 Worker：%v", err)
	}
	client := i.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务调用失败：%v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "读取目标服务响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务返回错误（HTTP %d）", resp.StatusCode)
	}
	if !json.Valid(data) {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务响应格式无效")
	}
	return data, http.StatusOK, nil
}

func (s *Service) invokeWorker(ctx context.Context, worker, keyRef string, body []byte) ([]byte, int, error) {
	invoker := s.WorkerInvoker
	if invoker == nil {
		invoker = HTTPWorkerInvoker{ResolveEndpoint: s.WorkerEndpoint, Secrets: s.Secrets, HTTP: s.httpClient}
	}
	return invoker.Invoke(ctx, worker, keyRef, body)
}

func (s *Service) forwardChat(ctx context.Context, target TargetConfig, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	if target.Token != "" {
		req.Header.Set("Authorization", "Bearer "+target.Token)
	}
	client := target.client
	if client == nil {
		client = s.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务调用失败：%v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "读取目标服务响应失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务返回错误（HTTP %d）", resp.StatusCode)
	}
	if !json.Valid(data) {
		return nil, http.StatusBadGateway, errorf(http.StatusBadGateway, "目标服务响应格式无效")
	}
	return data, http.StatusOK, nil
}

func mockChatResponse(endpoint, version string, body []byte) []byte {
	content := fmt.Sprintf("[mock] %s %s 已收到请求", endpoint, version)
	var input struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &input) == nil {
		for i := len(input.Messages) - 1; i >= 0; i-- {
			if input.Messages[i].Role == "user" && strings.TrimSpace(input.Messages[i].Content) != "" {
				text := strings.TrimSpace(input.Messages[i].Content)
				if len(text) > 200 {
					text = text[:200]
				}
				content = fmt.Sprintf("[mock] %s %s: %s", endpoint, version, text)
				break
			}
		}
	}
	resp := map[string]any{
		"id":      "chatcmpl-" + endpoint,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   endpoint,
		"choices": []map[string]any{{
			"index": 0,
			"message": map[string]string{
				"role":    "assistant",
				"content": content,
			},
			"finish_reason": "stop",
		}},
	}
	raw, _ := json.Marshal(resp)
	return raw
}

func callerName(c *authpkg.CallerIdentity) string {
	if c == nil {
		return ""
	}
	return c.Username
}

func callerRole(c *authpkg.CallerIdentity) string {
	if c == nil {
		return ""
	}
	return c.Role
}
