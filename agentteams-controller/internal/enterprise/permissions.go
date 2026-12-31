package enterprise

import (
	"context"
	"sort"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CallerScope describes the enterprise visibility of one caller, derived from
// the current Human CR fields attached to the authenticated identity and the
// synced WeCom organization members. Permission levels follow the controller
// scale: 1 admin, 2 team-scoped, 3 worker-scoped.
type CallerScope struct {
	Admin        bool
	Level        int
	Teams        map[string]bool
	Workers      map[string]bool
	DepartmentID int
	Member       *Member

	// ShareTeams is the union used for enterprise agent sharing decisions:
	// the caller's existing team scope plus teams whose CR lists the caller
	// as an admin or human member.
	ShareTeams map[string]bool
	// SharedWorkerPerm / SharedManagedPerm map an agent name to the highest
	// permission across shares granted to ShareTeams. Team maps record the
	// team to attribute usage to (deterministic when several teams match).
	SharedWorkerPerm  map[string]string
	SharedWorkerTeam  map[string]string
	SharedManagedPerm map[string]string
	SharedManagedTeam map[string]string
}

func shareRank(permission string) int {
	switch permission {
	case SharePermissionUse:
		return 2
	case SharePermissionRead:
		return 1
	}
	return 0
}

func mergeShareGrant(perms, teams map[string]string, share AgentShare) {
	name := share.AgentName
	cur := perms[name]
	rank := shareRank(share.Permission)
	switch {
	case rank > shareRank(cur):
		perms[name] = share.Permission
		teams[name] = share.Team
	case rank == shareRank(cur) && rank > 0:
		if existing, ok := teams[name]; !ok || existing == "" || share.Team < existing {
			teams[name] = share.Team
		}
	}
}

func humanInTeam(caller *authpkg.CallerIdentity, team v1beta1.Team) bool {
	if caller == nil || (caller.Username == "" && caller.MatrixUserID == "") {
		return false
	}
	match := func(name, matrixID string) bool {
		if name != "" && name == caller.Username {
			return true
		}
		return matrixID != "" && caller.MatrixUserID != "" && matrixID == caller.MatrixUserID
	}
	if admin := team.Spec.Admin; admin != nil && match(admin.Name, admin.MatrixUserID) {
		return true
	}
	for _, member := range team.Spec.HumanMembers {
		if match(member.Name, member.MatrixUserID) {
			return true
		}
	}
	return false
}

func resolveCallerScope(ctx context.Context, caller *authpkg.CallerIdentity) CallerScope {
	scope := CallerScope{Level: 3, Teams: map[string]bool{}, Workers: map[string]bool{}}
	if caller == nil {
		return scope
	}
	if isAdminCaller(caller) {
		scope.Admin = true
		scope.Level = 1
		return scope
	}
	scope.Level = caller.HumanPermissionLevel
	if scope.Level < 1 || scope.Level > 3 {
		scope.Level = 3
	}
	for _, t := range caller.Teams {
		if t != "" {
			scope.Teams[t] = true
		}
	}
	if caller.Team != "" {
		scope.Teams[caller.Team] = true
	}
	for _, w := range caller.AccessibleWorkers {
		if w != "" {
			scope.Workers[w] = true
		}
	}
	return scope
}

// resolveScope resolves the caller scope and binds the synced member record
// (primary department, WeCom rule-derived teams/workers) when present. It
// also resolves the additive enterprise agent team-sharing overlay.
func (s *Service) resolveScope(ctx context.Context, caller *authpkg.CallerIdentity) CallerScope {
	scope := resolveCallerScope(ctx, caller)
	if caller == nil || scope.Admin {
		return scope
	}
	state, err := s.cachedState(ctx)
	if err != nil || state == nil {
		return scope
	}
	for i := range state.Members {
		m := state.Members[i]
		if m.Human == caller.Username && m.Active {
			cp := m
			scope.Member = &cp
			scope.DepartmentID = m.DepartmentID
			if len(scope.Teams) == 0 {
				for _, t := range m.Teams {
					if t != "" {
						scope.Teams[t] = true
					}
				}
			}
			if len(scope.Workers) == 0 {
				for _, w := range m.Workers {
					if w != "" {
						scope.Workers[w] = true
					}
				}
			}
			break
		}
	}
	scope.ShareTeams = map[string]bool{}
	for t := range scope.Teams {
		scope.ShareTeams[t] = true
	}
	scope.SharedWorkerPerm = map[string]string{}
	scope.SharedWorkerTeam = map[string]string{}
	scope.SharedManagedPerm = map[string]string{}
	scope.SharedManagedTeam = map[string]string{}
	if len(state.AgentShares) == 0 {
		return scope
	}
	// Team CR human membership also makes a caller a member for sharing
	// (for example an L3 worker-scoped Human who belongs to a team room).
	if s.client != nil {
		var teams v1beta1.TeamList
		if err := s.client.List(ctx, &teams, client.InNamespace(s.namespace)); err == nil {
			for _, team := range teams.Items {
				if humanInTeam(caller, team) {
					scope.ShareTeams[team.Name] = true
				}
			}
		}
	}
	for _, share := range state.AgentShares {
		if !scope.ShareTeams[share.Team] {
			continue
		}
		switch share.AgentKind {
		case AgentKindWorker:
			mergeShareGrant(scope.SharedWorkerPerm, scope.SharedWorkerTeam, share)
		case AgentKindManaged:
			mergeShareGrant(scope.SharedManagedPerm, scope.SharedManagedTeam, share)
		}
	}
	return scope
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// workerExistingVisible reports whether a worker falls inside the caller's
// pre-existing enterprise scope. Administrators see all workers; L3 sees
// explicitly assigned workers; L2 sees workers belonging to their accessible
// teams (resolved from Team CRs and Worker labels).
func (s *Service) workerExistingVisible(ctx context.Context, scope CallerScope, worker string) bool {
	if scope.Admin {
		return true
	}
	if worker == "" {
		return false
	}
	if scope.Workers[worker] {
		return true
	}
	if len(scope.Teams) == 0 || s.client == nil {
		return false
	}
	var teams v1beta1.TeamList
	if err := s.client.List(ctx, &teams, client.InNamespace(s.namespace)); err != nil {
		return false
	}
	for _, team := range teams.Items {
		if !scope.Teams[team.Name] {
			continue
		}
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == worker {
				return true
			}
		}
	}
	var w v1beta1.Worker
	if err := s.client.Get(ctx, client.ObjectKey{Name: worker, Namespace: s.namespace}, &w); err == nil {
		if team := w.Labels["agentteams.io/team"]; team != "" && scope.Teams[team] {
			return true
		}
	}
	return false
}

// workerVisible reports whether a worker is readable by the caller: existing
// scope (accessibleWorkers / accessibleTeams / Team membership) union an
// enterprise agent share granted to one of the caller's teams. Share grants
// never narrow the existing scope.
func (s *Service) workerVisible(ctx context.Context, scope CallerScope, worker string) bool {
	if scope.Admin {
		return true
	}
	if worker == "" {
		return false
	}
	if s.workerExistingVisible(ctx, scope, worker) {
		return true
	}
	return shareRank(scope.SharedWorkerPerm[worker]) > 0
}

// workerUsable reports whether the caller may execute against a worker via
// the shared-agent overlay. Existing access keeps its original behaviour;
// share-derived access additionally requires the "use" permission.
func (s *Service) workerUsable(ctx context.Context, scope CallerScope, worker string) bool {
	if scope.Admin {
		return true
	}
	if worker == "" {
		return false
	}
	if s.workerExistingVisible(ctx, scope, worker) {
		return true
	}
	return scope.SharedWorkerPerm[worker] == SharePermissionUse
}

// OrganizationFor returns the organization view bounded by the caller's
// permission level. Administrators see the full directory and rules; scoped
// callers only see their own member record and department names.
func (s *Service) OrganizationFor(ctx context.Context, caller *authpkg.CallerIdentity) (*Organization, error) {
	org, err := s.Organization(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.resolveScope(ctx, caller)
	if scope.Admin {
		return org, nil
	}
	filtered := &Organization{
		Departments: []Department{},
		Members:     []Member{},
		Rules:       []Rule{},
		SyncedAt:    org.SyncedAt,
	}
	if scope.Member != nil {
		filtered.Members = append(filtered.Members, *scope.Member)
		deptID := scope.Member.DepartmentID
		for _, d := range org.Departments {
			if d.ID == deptID {
				filtered.Departments = append(filtered.Departments, d)
			}
		}
	}
	return filtered, nil
}

// ResourcesFor returns the resource catalog bounded by the caller's
// permission level. Administrators see everything; scoped callers only see
// their accessible teams and workers, without deployment/MCP inventory.
func (s *Service) ResourcesFor(ctx context.Context, caller *authpkg.CallerIdentity) (*Resources, error) {
	if isAdminCaller(caller) {
		return s.Resources(ctx)
	}
	full, err := s.Resources(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.resolveScope(ctx, caller)
	out := &Resources{
		Teams:               []string{},
		Workers:             []WorkerResource{},
		Targets:             map[string]string{},
		DeployTargets:       map[string]string{},
		MCPServers:          []string{},
		WeCom:               full.WeCom,
		SyncIntervalSeconds: full.SyncIntervalSeconds,
		SharedAgents:        []SharedAgentResource{},
	}
	for _, team := range full.Teams {
		if scope.Teams[team] {
			out.Teams = append(out.Teams, team)
		}
	}
	for _, worker := range full.Workers {
		if s.workerVisible(ctx, scope, worker.Name) {
			entry := worker
			if perm := scope.SharedWorkerPerm[worker.Name]; perm != "" {
				entry.Shared = true
				entry.Permission = perm
			}
			out.Workers = append(out.Workers, entry)
		}
	}
	// Managed agents shared with the caller's teams are visible as
	// deployment targets (read or use).
	for name, perm := range scope.SharedManagedPerm {
		if perm == "" {
			continue
		}
		if kind, ok := full.DeployTargets[name]; ok && kind == AgentKindManaged {
			out.DeployTargets[name] = kind
			out.Targets[name] = kind
		}
	}
	if state, err := s.cachedState(ctx); err == nil && state != nil {
		out.SharedAgents = sharedAgentResources(state, scope.ShareTeams)
	}
	return out, nil
}

// sharedAgentResources groups matching agent shares by agent, keeping the
// highest permission and the sorted set of teams that grant it. When teams is
// nil every share is included (administrator view).
func sharedAgentResources(state *State, teams map[string]bool) []SharedAgentResource {
	if state == nil {
		return []SharedAgentResource{}
	}
	type aggregate struct {
		permission string
		teams      map[string]bool
	}
	byAgent := map[string]*aggregate{}
	keyOrder := map[string][2]string{}
	for _, share := range state.AgentShares {
		if teams != nil && !teams[share.Team] {
			continue
		}
		key := share.AgentKind + "/" + share.AgentName
		agg := byAgent[key]
		if agg == nil {
			agg = &aggregate{teams: map[string]bool{}}
			byAgent[key] = agg
			keyOrder[key] = [2]string{share.AgentKind, share.AgentName}
		}
		if shareRank(share.Permission) > shareRank(agg.permission) {
			agg.permission = share.Permission
		}
		if share.Team != "" {
			agg.teams[share.Team] = true
		}
	}
	out := make([]SharedAgentResource, 0, len(byAgent))
	keys := make([]string, 0, len(byAgent))
	for key := range byAgent {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		agg := byAgent[key]
		parts := keyOrder[key]
		out = append(out, SharedAgentResource{
			AgentKind:  parts[0],
			AgentName:  parts[1],
			Permission: agg.permission,
			Teams:      sortedKeys(agg.teams),
		})
	}
	return out
}

// MCPPoliciesFor returns MCP tool policies visible to the caller. Writes stay
// administrator-only.
func (s *Service) MCPPoliciesFor(ctx context.Context, caller *authpkg.CallerIdentity) ([]ToolPolicy, error) {
	policies, err := s.MCPPolicies(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.resolveScope(ctx, caller)
	if scope.Admin {
		return policies, nil
	}
	out := make([]ToolPolicy, 0, len(policies))
	for _, policy := range policies {
		if s.workerVisible(ctx, scope, policy.Worker) {
			out = append(out, policy)
		}
	}
	return out, nil
}

// RecordAudit writes one enterprise audit event through the shared audit
// client when configured. Audit failures never break the operation.
func (s *Service) RecordAudit(ctx context.Context, caller *authpkg.CallerIdentity, action, target, detail string) {
	if s.Audit == nil {
		return
	}
	who, role := "", ""
	if caller != nil {
		who, role = caller.Username, caller.Role
	}
	s.Audit.Record(ctx, audit.Event{
		Who:    who,
		Role:   role,
		Target: target,
		Action: action,
		Detail: detail,
	})
}
