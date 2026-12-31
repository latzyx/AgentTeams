package enterprise

import (
	"context"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var shareNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validAgentKind(kind string) bool {
	return kind == AgentKindWorker || kind == AgentKindManaged
}

func validSharePermission(permission string) bool {
	return permission == SharePermissionRead || permission == SharePermissionUse
}

func validateShareFields(kind, name, team, permission string) error {
	if !validAgentKind(kind) {
		return errorf(http.StatusBadRequest, "智能体类型仅支持 worker 或 managed")
	}
	if !shareNamePattern.MatchString(name) {
		return errorf(http.StatusBadRequest, "智能体名称格式无效")
	}
	if !shareNamePattern.MatchString(team) {
		return errorf(http.StatusBadRequest, "团队名称格式无效")
	}
	if !validSharePermission(permission) {
		return errorf(http.StatusBadRequest, "共享权限仅支持 read 或 use")
	}
	return nil
}

func (s *Service) managedAgentExists(state *State, name string) bool {
	if target, ok := s.cfg.Targets[name]; ok && target.Kind == AgentKindManaged {
		return true
	}
	if state != nil {
		for _, image := range state.Images {
			if image.Name == name {
				return true
			}
		}
	}
	return false
}

func (s *Service) workerAgentExists(ctx context.Context, name string) (bool, error) {
	if s.client == nil {
		return false, errorf(http.StatusServiceUnavailable, "集群客户端不可用")
	}
	var worker v1beta1.Worker
	err := s.client.Get(ctx, client.ObjectKey{Name: name, Namespace: s.namespace}, &worker)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) teamAgentExists(ctx context.Context, team string) (bool, error) {
	if s.client == nil {
		return false, errorf(http.StatusServiceUnavailable, "集群客户端不可用")
	}
	var obj v1beta1.Team
	err := s.client.Get(ctx, client.ObjectKey{Name: team, Namespace: s.namespace}, &obj)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func findAgentShareIndex(shares []AgentShare, kind, name, team string) int {
	for i := range shares {
		if shares[i].AgentKind == kind && shares[i].AgentName == name && shares[i].Team == team {
			return i
		}
	}
	return -1
}

func sortAgentShares(shares []AgentShare) {
	sort.Slice(shares, func(i, j int) bool {
		if shares[i].AgentKind != shares[j].AgentKind {
			return shares[i].AgentKind < shares[j].AgentKind
		}
		if shares[i].AgentName != shares[j].AgentName {
			return shares[i].AgentName < shares[j].AgentName
		}
		return shares[i].Team < shares[j].Team
	})
}

// shareVisibleToScope reports whether a scoped (L2/L3) caller may read one
// share record: either the share targets one of the caller's teams, or it is
// a share of a Worker explicitly assigned to the caller (their own scope).
func shareVisibleToScope(scope CallerScope, share AgentShare) bool {
	if scope.Admin {
		return true
	}
	if scope.ShareTeams[share.Team] {
		return true
	}
	return share.AgentKind == AgentKindWorker && scope.Workers[share.AgentName]
}

// ListAgentShares returns shares visible to the caller: all shares for an
// administrator, otherwise only shares in the caller's team/own scope.
func (s *Service) ListAgentShares(ctx context.Context, caller *authpkg.CallerIdentity) ([]AgentShare, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.resolveScope(ctx, caller)
	out := make([]AgentShare, 0, len(state.AgentShares))
	for _, share := range state.AgentShares {
		if scope.Admin || shareVisibleToScope(scope, share) {
			out = append(out, share)
		}
	}
	sortAgentShares(out)
	return out, nil
}

// SharesForAgent returns the team shares of one enterprise agent, filtered to
// the caller's readable scope.
func (s *Service) SharesForAgent(ctx context.Context, caller *authpkg.CallerIdentity, kind, name string) ([]AgentShare, error) {
	if !validAgentKind(kind) {
		return nil, errorf(http.StatusBadRequest, "智能体类型仅支持 worker 或 managed")
	}
	if !shareNamePattern.MatchString(name) {
		return nil, errorf(http.StatusBadRequest, "智能体名称格式无效")
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.resolveScope(ctx, caller)
	out := make([]AgentShare, 0)
	for _, share := range state.AgentShares {
		if share.AgentKind != kind || share.AgentName != name {
			continue
		}
		if scope.Admin || shareVisibleToScope(scope, share) {
			out = append(out, share)
		}
	}
	sortAgentShares(out)
	return out, nil
}

// SharedAgentsForTeam returns the agents shared with one team. Administrators
// may query any team; scoped callers only their own teams.
func (s *Service) SharedAgentsForTeam(ctx context.Context, caller *authpkg.CallerIdentity, team string) ([]AgentShare, error) {
	if !shareNamePattern.MatchString(team) {
		return nil, errorf(http.StatusBadRequest, "团队名称格式无效")
	}
	scope := s.resolveScope(ctx, caller)
	if !scope.Admin && !scope.ShareTeams[team] {
		return nil, errorf(http.StatusForbidden, "无权查看该团队")
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AgentShare, 0)
	for _, share := range state.AgentShares {
		if share.Team == team {
			out = append(out, share)
		}
	}
	sortAgentShares(out)
	return out, nil
}

// CreateAgentShare grants a team read or use access to one enterprise agent.
func (s *Service) CreateAgentShare(ctx context.Context, kind, name, team, permission string) (*AgentShare, error) {
	kind = strings.TrimSpace(kind)
	name = strings.TrimSpace(name)
	team = strings.TrimSpace(team)
	permission = strings.TrimSpace(permission)
	if err := validateShareFields(kind, name, team, permission); err != nil {
		return nil, err
	}
	exists, err := s.teamAgentExists(ctx, team)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errorf(http.StatusBadRequest, "团队不存在")
	}
	if kind == AgentKindWorker {
		exists, err := s.workerAgentExists(ctx, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, errorf(http.StatusNotFound, "智能体不存在")
		}
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if kind == AgentKindManaged && !s.managedAgentExists(state, name) {
		return nil, errorf(http.StatusNotFound, "智能体不存在")
	}
	if findAgentShareIndex(state.AgentShares, kind, name, team) >= 0 {
		return nil, errorf(http.StatusConflict, "该共享已存在")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	share := AgentShare{
		AgentKind:  kind,
		AgentName:  name,
		Team:       team,
		Permission: permission,
		Revision:   "share-" + randomHexID(6),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	state.AgentShares = append(state.AgentShares, share)
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	cp := share
	return &cp, nil
}

// UpdateAgentShare changes the permission of an existing share. The supplied
// revision must match the stored share revision.
func (s *Service) UpdateAgentShare(ctx context.Context, kind, name, team, permission, revision string) (*AgentShare, error) {
	kind = strings.TrimSpace(kind)
	name = strings.TrimSpace(name)
	team = strings.TrimSpace(team)
	permission = strings.TrimSpace(permission)
	revision = strings.TrimSpace(revision)
	if err := validateShareFields(kind, name, team, permission); err != nil {
		return nil, err
	}
	if revision == "" {
		return nil, errorf(http.StatusBadRequest, "缺少共享版本号")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	index := findAgentShareIndex(state.AgentShares, kind, name, team)
	if index < 0 {
		return nil, errorf(http.StatusNotFound, "共享不存在")
	}
	share := &state.AgentShares[index]
	if share.Revision != revision {
		return nil, errorf(http.StatusConflict, "共享配置已变化，请刷新")
	}
	share.Permission = permission
	share.Revision = "share-" + randomHexID(6)
	share.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	cp := *share
	return &cp, nil
}

// DeleteAgentShare removes a team share. The supplied revision must match.
func (s *Service) DeleteAgentShare(ctx context.Context, kind, name, team, revision string) error {
	kind = strings.TrimSpace(kind)
	name = strings.TrimSpace(name)
	team = strings.TrimSpace(team)
	revision = strings.TrimSpace(revision)
	if !validAgentKind(kind) {
		return errorf(http.StatusBadRequest, "智能体类型仅支持 worker 或 managed")
	}
	if !shareNamePattern.MatchString(name) || !shareNamePattern.MatchString(team) {
		return errorf(http.StatusBadRequest, "智能体或团队名称格式无效")
	}
	if revision == "" {
		return errorf(http.StatusBadRequest, "缺少共享版本号")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	index := findAgentShareIndex(state.AgentShares, kind, name, team)
	if index < 0 {
		return errorf(http.StatusNotFound, "共享不存在")
	}
	if state.AgentShares[index].Revision != revision {
		return errorf(http.StatusConflict, "共享配置已变化，请刷新")
	}
	state.AgentShares = append(state.AgentShares[:index], state.AgentShares[index+1:]...)
	return s.saveState(ctx, state)
}
