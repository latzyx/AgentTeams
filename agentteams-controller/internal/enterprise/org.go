package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Organization returns the current synced directory state.
func (s *Service) Organization(ctx context.Context) (*Organization, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	rules := state.Rules
	if state.Incomplete && len(state.PendingRules) > 0 {
		rules = state.PendingRules
	}
	return &Organization{
		Departments:  state.Departments,
		Members:      state.Members,
		Rules:        nonNilRules(rules),
		Incomplete:   state.Incomplete,
		PendingRules: state.PendingRules,
		SyncNotice:   state.SyncNotice,
		SyncedAt:     state.SyncedAt,
	}, nil
}

// Preview computes the organization diff for the supplied rules without
// changing any resource. rules == nil means "keep current rules".
func (s *Service) Preview(ctx context.Context, rules *[]Rule) (*Plan, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	plan, _, err := s.buildPlan(ctx, state, rules)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// Sync validates the preview revision and applies the plan to Human CRs.
func (s *Service) Sync(ctx context.Context, revision string, rules *[]Rule, confirmOffboarding bool) (*Plan, error) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	plan, members, err := s.buildPlan(ctx, state, rules)
	if err != nil {
		return nil, err
	}
	if revision != plan.Revision {
		return nil, errorf(http.StatusConflict, "组织架构已变化，请重新预览")
	}
	if len(plan.Issues) > 0 {
		return nil, errorf(http.StatusBadRequest, "%s", plan.Issues[0])
	}
	if plan.NeedsConfirmation && !confirmOffboarding {
		return nil, errorf(http.StatusBadRequest, "需要确认停用离职或不再可见的账号")
	}
	effectiveRules := plan.Rules
	state.Incomplete = true
	state.PendingRules = effectiveRules
	state.SyncNotice = ""
	if err := s.store.Save(ctx, state); err != nil {
		return nil, err
	}
	if err := s.applyPlan(ctx, plan); err != nil {
		state.Incomplete = true
		state.PendingRules = effectiveRules
		state.SyncNotice = "上次同步尚未完成：" + err.Error()
		_ = s.store.Save(ctx, state)
		return nil, errorf(http.StatusInternalServerError, "同步未完成：%v", err)
	}
	// Offboarded/suspended members lose every existing session immediately.
	for _, change := range plan.Changes {
		if !change.After.Active && change.After.Human != "" {
			s.revokeSessionsForUser(change.After.Human)
		}
	}
	for i := range members {
		if members[i].Active {
			members[i].Phase = "Active"
		} else {
			members[i].Phase = "Suspended"
		}
	}
	state.Departments = plan.Departments
	state.Members = members
	state.Rules = effectiveRules
	state.SyncedAt = time.Now().UTC().Format(time.RFC3339)
	state.Incomplete = false
	state.PendingRules = nil
	state.SyncNotice = ""
	state.Revision = plan.Revision
	if err := s.store.Save(ctx, state); err != nil {
		return nil, err
	}
	return plan, nil
}

func (s *Service) applyPlan(ctx context.Context, plan *Plan) error {
	if s.client == nil {
		return errorf(http.StatusServiceUnavailable, "集群客户端不可用")
	}
	for _, change := range plan.Changes {
		m := change.After
		if !m.Active {
			if err := s.deleteHuman(ctx, m.Human); err != nil {
				return err
			}
			continue
		}
		if err := s.upsertHuman(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) upsertHuman(ctx context.Context, m Member) error {
	level := m.PermissionLevel
	if level < 1 || level > 3 {
		level = 3
	}
	key := client.ObjectKey{Name: m.Human, Namespace: s.namespace}
	for attempt := 0; attempt < 3; attempt++ {
		var human v1beta1.Human
		err := s.client.Get(ctx, key, &human)
		if apierrors.IsNotFound(err) {
			human = v1beta1.Human{
				ObjectMeta: metav1.ObjectMeta{Name: m.Human, Namespace: s.namespace},
			}
			s.stampHuman(&human)
			human.Spec = v1beta1.HumanSpec{
				DisplayName:       m.Name,
				PermissionLevel:   level,
				AccessibleTeams:   append([]string(nil), m.Teams...),
				AccessibleWorkers: append([]string(nil), m.Workers...),
				Note:              "wecom:" + m.UserID,
			}
			if err := s.client.Create(ctx, &human); err != nil {
				if apierrors.IsAlreadyExists(err) {
					continue
				}
				return err
			}
			return nil
		}
		if err != nil {
			return err
		}
		human.Spec.DisplayName = m.Name
		human.Spec.PermissionLevel = level
		human.Spec.AccessibleTeams = append([]string(nil), m.Teams...)
		human.Spec.AccessibleWorkers = append([]string(nil), m.Workers...)
		human.Spec.Note = "wecom:" + m.UserID
		if err := s.client.Update(ctx, &human); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return errorf(http.StatusConflict, "更新成员 %s 时发生冲突，请重试", m.Human)
}

func (s *Service) deleteHuman(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	var human v1beta1.Human
	err := s.client.Get(ctx, client.ObjectKey{Name: name, Namespace: s.namespace}, &human)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.client.Delete(ctx, &human); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

func (s *Service) stampHuman(human *v1beta1.Human) {
	if s.controllerName == "" {
		return
	}
	if human.Labels == nil {
		human.Labels = map[string]string{}
	}
	human.Labels[v1beta1.LabelController] = s.controllerName
}

func (s *Service) buildPlan(ctx context.Context, state *State, submitted *[]Rule) (*Plan, []Member, error) {
	if s.dir == nil {
		return nil, nil, errorf(http.StatusBadRequest, "请先在 Controller 配置企业微信")
	}
	departments, err := s.dir.Departments(ctx)
	if err != nil {
		return nil, nil, errorf(http.StatusBadGateway, "读取企业微信部门失败：%v", err)
	}
	users, err := s.dir.Users(ctx)
	if err != nil {
		return nil, nil, errorf(http.StatusBadGateway, "读取企业微信通讯录失败：%v", err)
	}
	if departments == nil {
		departments = []Department{}
	}
	rules := state.Rules
	if submitted != nil {
		rules = *submitted
	}
	rules = cloneRules(rules)
	issues := validateRules(rules)

	deptIDs := map[int]bool{}
	for _, d := range departments {
		deptIDs[d.ID] = true
	}
	oldByUser := map[string]Member{}
	for _, m := range state.Members {
		oldByUser[m.UserID] = m
	}

	newMembers := map[string]Member{}
	dirUsers := map[string]bool{}
	for _, identity := range users {
		dirUsers[identity.UserID] = true
		deptID := identity.MainDepartment
		if deptID == 0 && len(identity.DepartmentIDs) > 0 {
			deptID = identity.DepartmentIDs[0]
		}
		m := Member{
			DepartmentID: deptID,
			Name:         identity.Name,
			UserID:       identity.UserID,
			Position:     identity.Position,
			Leader:       identity.Leader,
			Active:       identity.Active && deptIDs[deptID],
		}
		if old, ok := oldByUser[identity.UserID]; ok && old.Human != "" {
			m.Human = old.Human
		} else {
			m.Human = humanNameFor(identity.UserID)
		}
		applyRule(&m, rules)
		if old, ok := oldByUser[identity.UserID]; ok && old.Phase != "" {
			m.Phase = old.Phase
		} else if m.Active {
			m.Phase = "Pending"
		}
		newMembers[identity.UserID] = m
	}

	// Members that disappeared from the directory stay listed as suspended.
	finalMembers := make([]Member, 0, len(newMembers)+len(state.Members))
	for _, m := range newMembers {
		finalMembers = append(finalMembers, m)
	}
	for _, old := range state.Members {
		if _, ok := newMembers[old.UserID]; ok {
			continue
		}
		inactive := old
		inactive.Active = false
		newMembers[old.UserID] = inactive
		finalMembers = append(finalMembers, inactive)
	}
	sort.Slice(finalMembers, func(i, j int) bool {
		if finalMembers[i].DepartmentID != finalMembers[j].DepartmentID {
			return finalMembers[i].DepartmentID < finalMembers[j].DepartmentID
		}
		return finalMembers[i].UserID < finalMembers[j].UserID
	})

	changes := make([]Change, 0)
	total := 0
	needsConfirmation := false
	for _, after := range finalMembers {
		if after.Active {
			total++
		}
		old, existed := oldByUser[after.UserID]
		if !existed {
			changes = append(changes, Change{Action: "create", After: after})
			continue
		}
		before := old
		switch {
		case old.Active && !after.Active:
			action := "suspend"
			if !dirUsers[after.UserID] {
				action = "missing"
			}
			changes = append(changes, Change{Action: action, Before: &before, After: after})
			needsConfirmation = true
		case !old.Active && after.Active:
			changes = append(changes, Change{Action: "restore", Before: &before, After: after})
		case old.Active && after.Active:
			if old.DepartmentID != after.DepartmentID {
				changes = append(changes, Change{Action: "transfer", Before: &before, After: after})
			} else if !memberEqual(old, after) {
				changes = append(changes, Change{Action: "update", Before: &before, After: after})
			}
		}
	}

	removed := make([]Department, 0)
	for _, old := range state.Departments {
		if !deptIDs[old.ID] {
			removed = append(removed, old)
		}
	}

	revisionInput, _ := json.Marshal(struct {
		Departments []Department `json:"departments"`
		Members     []Member     `json:"members"`
		Rules       []Rule       `json:"rules"`
	}{departments, finalMembers, rules})
	sum := sha256.Sum256(revisionInput)
	plan := &Plan{
		Revision:          hex.EncodeToString(sum[:8]),
		Departments:       departments,
		Changes:           changes,
		Removed:           removed,
		Total:             total,
		Rules:             rules,
		Issues:            issues,
		NeedsConfirmation: needsConfirmation,
	}
	return plan, finalMembers, nil
}

func validateRules(rules []Rule) []string {
	issues := []string{}
	seen := map[int]bool{}
	for _, r := range rules {
		if seen[r.DepartmentID] {
			issues = append(issues, "同一部门只能配置一条授权规则")
		}
		seen[r.DepartmentID] = true
		if r.PermissionLevel < 0 || r.PermissionLevel > 3 {
			issues = append(issues, "权限级别必须为 1、2 或 3")
		}
		if len(r.Teams) > 0 && len(r.Workers) > 0 {
			issues = append(issues, "部门授权只能选择团队或 Agent 之一")
		}
	}
	return issues
}

func applyRule(m *Member, rules []Rule) {
	m.Teams = nil
	m.Workers = nil
	m.PermissionLevel = 3
	for _, r := range rules {
		if r.DepartmentID != m.DepartmentID {
			continue
		}
		if r.PermissionLevel == 1 {
			m.PermissionLevel = 1
			return
		}
		if len(r.Teams) > 0 {
			m.PermissionLevel = 2
			m.Teams = append([]string(nil), r.Teams...)
			return
		}
		if len(r.Workers) > 0 {
			m.PermissionLevel = 3
			m.Workers = append([]string(nil), r.Workers...)
			return
		}
		if r.PermissionLevel == 2 || r.PermissionLevel == 3 {
			m.PermissionLevel = r.PermissionLevel
		}
		return
	}
}

func cloneRules(rules []Rule) []Rule {
	out := make([]Rule, 0, len(rules))
	for _, r := range rules {
		cp := Rule{DepartmentID: r.DepartmentID, PermissionLevel: r.PermissionLevel}
		if len(r.Teams) > 0 {
			cp.Teams = append([]string(nil), r.Teams...)
		}
		if len(r.Workers) > 0 {
			cp.Workers = append([]string(nil), r.Workers...)
		}
		out = append(out, cp)
	}
	return out
}

func nonNilRules(rules []Rule) []Rule {
	if rules == nil {
		return []Rule{}
	}
	return rules
}

func humanNameFor(userID string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(userID) {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if valid {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		name = "user"
	}
	name = "wecom-" + name
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

func memberEqual(a, b Member) bool {
	if a.DepartmentID != b.DepartmentID || a.Name != b.Name || a.Position != b.Position ||
		a.Leader != b.Leader || a.Active != b.Active || a.PermissionLevel != b.PermissionLevel {
		return false
	}
	if len(a.Teams) != len(b.Teams) || len(a.Workers) != len(b.Workers) {
		return false
	}
	for i := range a.Teams {
		if a.Teams[i] != b.Teams[i] {
			return false
		}
	}
	for i := range a.Workers {
		if a.Workers[i] != b.Workers[i] {
			return false
		}
	}
	return true
}

// Resources returns the resource catalog used by every enterprise screen.
func (s *Service) Resources(ctx context.Context) (*Resources, error) {
	out := &Resources{
		Teams:               []string{},
		Workers:             []WorkerResource{},
		Targets:             map[string]string{},
		WeCom:               s.WeComEnabled(),
		SyncIntervalSeconds: s.cfg.SyncInterval,
	}
	if s.client != nil {
		var teams v1beta1.TeamList
		if err := s.client.List(ctx, &teams, client.InNamespace(s.namespace)); err != nil {
			return nil, err
		}
		for _, team := range teams.Items {
			out.Teams = append(out.Teams, team.Name)
		}
		sort.Strings(out.Teams)

		var workers v1beta1.WorkerList
		if err := s.client.List(ctx, &workers, client.InNamespace(s.namespace)); err != nil {
			return nil, err
		}
		for i := range workers.Items {
			w := &workers.Items[i]
			out.Workers = append(out.Workers, WorkerResource{
				Name:      w.Name,
				Published: w.Annotations[v1beta1.WorkerAPIDomain] != "",
			})
		}
		sort.Slice(out.Workers, func(i, j int) bool { return out.Workers[i].Name < out.Workers[j].Name })
	}
	for name, target := range s.cfg.Targets {
		if target.Kind == "managed" || target.Kind == "remote" {
			out.Targets[name] = target.Kind
		}
	}
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	for _, agent := range state.RemoteAgents {
		out.Targets[agent.Name] = "remote"
	}
	for _, image := range state.Images {
		out.Targets[image.Name] = "managed"
	}
	mcpNames, err := s.mcpServerNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range mcpNames {
		out.Targets[name] = "mcp"
	}
	return out, nil
}
