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
// (primary department, WeCom rule-derived teams/workers) when present.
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

// workerVisible reports whether a worker falls inside the caller's enterprise
// scope. Administrators see all workers; L3 sees explicitly assigned workers;
// L2 sees workers belonging to their accessible teams (resolved from Team CRs
// and Worker labels).
func (s *Service) workerVisible(ctx context.Context, scope CallerScope, worker string) bool {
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
	}
	for _, team := range full.Teams {
		if scope.Teams[team] {
			out.Teams = append(out.Teams, team)
		}
	}
	for _, worker := range full.Workers {
		if s.workerVisible(ctx, scope, worker.Name) {
			out.Workers = append(out.Workers, worker)
		}
	}
	return out, nil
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
