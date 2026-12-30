package enterprise

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise/wecom"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	directoryKey  = "agentteams.io/directory-owner"
	departmentKey = "agentteams.io/primary-department"
	leaderKey     = "agentteams.io/department-leader"
	positionKey   = "agentteams.io/position"
	epochKey      = "agentteams.io/session-epoch"
)

// Access is derived from one primary department only. No role escalation
// from reporting lines, department leadership or secondary affiliations.
type Rule struct {
	DepartmentID int64    `json:"departmentId"`
	Teams        []string `json:"teams,omitempty"`
	Workers      []string `json:"workers,omitempty"`
}

type organizationState struct {
	Issuer           string             `json:"issuer,omitempty"`
	Departments      []wecom.Department `json:"departments"`
	Rules            []Rule             `json:"rules"`
	SyncedAt         *time.Time         `json:"syncedAt,omitempty"`
	ApplyingUntil    *time.Time         `json:"applyingUntil,omitempty"`
	Incomplete       bool               `json:"incomplete,omitempty"`
	PendingRules     []Rule             `json:"pendingRules,omitempty"`
	DepartmentEpochs map[int64]string   `json:"departmentEpochs,omitempty"`
	SyncNotice       string             `json:"syncNotice,omitempty"`
}

type employee struct {
	wecom.Member
	Human   string   `json:"human"`
	Level   int      `json:"permissionLevel"`
	Teams   []string `json:"teams,omitempty"`
	Workers []string `json:"workers,omitempty"`
	Phase   string   `json:"phase,omitempty"`
}

type directoryChange struct {
	Action  string    `json:"action"`
	Before  *employee `json:"before,omitempty"`
	After   employee  `json:"after"`
	missing bool
}

type plan struct {
	Revision          string             `json:"revision"`
	Departments       []wecom.Department `json:"departments"`
	Removed           []wecom.Department `json:"removed"`
	Rules             []Rule             `json:"rules"`
	Changes           []directoryChange  `json:"changes"`
	Issues            []string           `json:"issues"`
	NeedsConfirmation bool               `json:"needsConfirmation"`
	Total             int                `json:"total"`
	humans            map[string]*v1.Human
	state             organizationState
	secret            *corev1.Secret
}

func (s *Service) humanName(uid string) string {
	return "wx-" + digest([]string{s.Controller, s.Directory.Issuer(), uid})[:28]
}

func (s *Service) managed(h *v1.Human) bool {
	src := h.Spec.IdentitySource
	return s.Directory != nil && src != nil && src.Issuer == s.Directory.Issuer() && src.Subject != "" &&
		h.Name == s.humanName(src.Subject) && h.Annotations[directoryKey] == src.Issuer
}

func employeeOf(h *v1.Human) employee {
	return employee{Member: wecom.Member{UserID: h.Spec.IdentitySource.Subject, Name: h.Spec.DisplayName,
		DepartmentID: memberDepartment(h), Leader: h.Annotations[leaderKey] == "true", Position: h.Annotations[positionKey], Active: !h.Suspended()},
		Human: h.Name, Level: h.Spec.PermissionLevel, Teams: h.Spec.AccessibleTeams, Workers: h.Spec.AccessibleWorkers}
}

func (s *Service) orgSnapshot(ctx context.Context) (*plan, error) {
	p := &plan{Changes: []directoryChange{}, Removed: []wecom.Department{}, Issues: []string{}, humans: map[string]*v1.Human{}}
	if s.Directory == nil {
		return nil, errors.New("尚未配置企业微信")
	}
	var err error
	p.secret, err = s.read(ctx, "directory", "wecom", &p.state)
	if err != nil {
		return nil, err
	}
	if p.state.Issuer != "" && p.state.Issuer != s.Directory.Issuer() {
		return nil, errors.New("已保存的组织属于另一家企业，请检查 CorpID")
	}
	var list v1.HumanList
	if err = s.Reader.List(ctx, &list, s.scope()...); err != nil {
		return nil, errStore
	}
	for i := range list.Items {
		h := &list.Items[i]
		p.humans[h.Name] = h
		if src := h.Spec.IdentitySource; src != nil && src.Issuer == s.Directory.Issuer() && !s.managed(h) {
			p.Issues = append(p.Issues, "已有非同步账号使用同一企业身份，请检查 "+h.Name)
		}
	}
	return p, nil
}

func (s *Service) organization(w http.ResponseWriter, r *http.Request) {
	p, err := s.orgSnapshot(r.Context())
	if err != nil {
		fail(w, 503, err.Error())
		return
	}
	members := []employee{}
	for _, h := range p.humans {
		if !s.managed(h) {
			continue
		}
		m := employeeOf(h)
		m.Phase = h.Status.Phase
		if h.Suspended() {
			m.Phase = "Suspended"
		}
		members = append(members, m)
	}
	sort.Slice(members, func(i, j int) bool { return members[i].UserID < members[j].UserID })
	p.state.DepartmentEpochs = nil
	send(w, struct {
		organizationState
		Members  []employee `json:"members"`
		Revision string     `json:"revision"`
	}{p.state, members, p.secret.ResourceVersion})
}

// Validate references with the uncached reader and the Controller selector.
// A missing resource must never silently turn a team grant into a wider one.
func (s *Service) checkRules(ctx context.Context, p *plan, depts map[int64]bool) (map[int64]Rule, error) {
	var teams v1.TeamList
	var workers v1.WorkerList
	if len(p.Rules) > 0 && (s.Reader.List(ctx, &teams, s.scope()...) != nil || s.Reader.List(ctx, &workers, s.scope()...) != nil) {
		return nil, errStore
	}
	teamSet, workerSet := map[string]bool{}, map[string]bool{}
	for _, t := range teams.Items {
		teamSet[t.Name] = t.DeletionTimestamp.IsZero()
	}
	for _, w := range workers.Items {
		workerSet[w.Name] = w.DeletionTimestamp.IsZero()
	}
	seen := map[int64]Rule{}
	sort.Slice(p.Rules, func(i, j int) bool { return p.Rules[i].DepartmentID < p.Rules[j].DepartmentID })
	for i := range p.Rules {
		rule := &p.Rules[i]
		if _, ok := seen[rule.DepartmentID]; ok || !depts[rule.DepartmentID] || len(rule.Teams) > 0 && len(rule.Workers) > 0 || len(rule.Teams)+len(rule.Workers) == 0 {
			p.Issues = append(p.Issues, fmt.Sprintf("请检查部门 %d 的授权，每部门只能配置一组团队或一组 Agent", rule.DepartmentID))
			continue
		}
		sort.Strings(rule.Teams)
		sort.Strings(rule.Workers)
		rule.Teams = slices.Compact(rule.Teams)
		rule.Workers = slices.Compact(rule.Workers)
		// Kubernetes omits empty lists on serialization. Normalize these so
		// an explicit [] in a grant cannot cause writes on every sync.
		if len(rule.Teams) == 0 {
			rule.Teams = nil
		}
		if len(rule.Workers) == 0 {
			rule.Workers = nil
		}
		for _, name := range rule.Teams {
			if !teamSet[name] {
				p.Issues = append(p.Issues, "团队不存在或不在当前实例中，"+name)
			}
		}
		for _, name := range rule.Workers {
			if !workerSet[name] {
				p.Issues = append(p.Issues, "Agent 不存在或不在当前实例中，"+name)
			}
		}
		seen[rule.DepartmentID] = *rule
	}
	return seen, nil
}

func (s *Service) preview(ctx context.Context, rules []Rule) (*plan, error) {
	directory, err := s.Directory.Directory(ctx)
	if err != nil {
		return nil, err
	}
	p, err := s.orgSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	if p.state.ApplyingUntil != nil && s.now().Before(*p.state.ApplyingUntil) {
		return nil, errConflict
	}
	p.Departments = directory.Departments
	p.Issues = append(p.Issues, directory.Issues...)
	if len(directory.Members) == 0 || len(p.Departments) == 0 {
		p.Issues = append(p.Issues, "企业微信返回空通讯录，请检查应用权限")
	}
	depts := map[int64]bool{}
	for _, d := range p.Departments {
		depts[d.ID] = true
	}
	for _, d := range p.state.Departments {
		if !depts[d.ID] {
			p.Removed = append(p.Removed, d)
		}
	}
	p.NeedsConfirmation = len(p.Removed) > 0
	p.Rules = rules
	if rules == nil {
		p.Rules = slices.Clone(p.state.Rules)
		if p.state.Incomplete {
			p.Rules = slices.Clone(p.state.PendingRules)
		}
	}
	grants, err := s.checkRules(ctx, p, depts)
	if err != nil {
		return nil, err
	}
	observed := map[string]bool{}
	for _, m := range directory.Members {
		name := s.humanName(m.UserID)
		h := p.humans[name]
		if observed[name] || h != nil && (!s.managed(h) || !h.DeletionTimestamp.IsZero() || h.Spec.IdentitySource.Subject != m.UserID) {
			p.Issues = append(p.Issues, "账号已存在或正在删除，请检查 "+name)
			continue
		}
		observed[name] = true
		if !m.Active && h == nil {
			continue
		}
		next := employee{Member: m, Human: name, Level: 3}
		if m.Active {
			p.Total++
			rule := grants[m.DepartmentID]
			next.Teams, next.Workers = rule.Teams, rule.Workers
			if len(next.Teams) > 0 {
				next.Level = 2
			}
			// Only a separate explicit administrator action can grant L1.
			if h != nil && h.Spec.PermissionLevel == 1 {
				next.Level = 1
				next.Teams, next.Workers = h.Spec.AccessibleTeams, h.Spec.AccessibleWorkers
			}
		}
		change := directoryChange{Action: "create", After: next}
		if h != nil {
			before := employeeOf(h)
			if reflect.DeepEqual(before, next) {
				continue
			}
			change.Before = &before
			switch {
			case before.Active && !m.Active:
				change.Action = "suspend"
				p.NeedsConfirmation = true
			case !before.Active && m.Active:
				change.Action = "restore"
			case before.DepartmentID != m.DepartmentID:
				change.Action = "transfer"
			default:
				change.Action = "update"
			}
		}
		p.Changes = append(p.Changes, change)
	}
	for _, h := range p.humans {
		if !s.managed(h) || observed[h.Name] || h.Suspended() || !h.DeletionTimestamp.IsZero() {
			continue
		}
		before := employeeOf(h)
		after := before
		after.Active = false
		after.Level, after.Teams, after.Workers = 3, nil, nil
		p.Changes = append(p.Changes, directoryChange{Action: "missing", Before: &before, After: after, missing: true})
		p.NeedsConfirmation = true
	}
	if p.Total == 0 {
		p.Issues = append(p.Issues, "没有可确认的在职员工，已阻止全员停用")
	}
	sort.Strings(p.Issues)
	sort.Slice(p.Changes, func(i, j int) bool {
		a, b := p.Changes[i].After, p.Changes[j].After
		if a.Active != b.Active {
			return !a.Active
		}
		return a.UserID < b.UserID
	})
	// A preview binds the exact proposed changes and the previous directory
	// revision. Routine Matrix status reconciles must not invalidate it.
	p.Revision = digest([]any{s.Directory.Issuer(), p.secret.ResourceVersion, p})
	return p, nil
}

func (s *Service) applyPerson(ctx context.Context, original *v1.Human, change directoryChange) error {
	if original == nil {
		return s.writePerson(ctx, nil, change)
	}
	// Matrix status updates and finalizer changes can race the preview.
	// Retry only those conflicts. Never overwrite a concurrent permission
	// decision, identity change, suspension, or a recreated Human.
	current := original
	for attempt := 1; ; attempt++ {
		err := s.writePerson(ctx, current.DeepCopy(), change)
		if !apierrors.IsConflict(err) || attempt >= 3 {
			return err
		}
		var fresh v1.Human
		if err := s.Reader.Get(ctx, client.ObjectKeyFromObject(original), &fresh); err != nil {
			return err
		}
		if !s.owns(&fresh) || !s.managed(&fresh) || !fresh.DeletionTimestamp.IsZero() || original.UID != fresh.UID ||
			!reflect.DeepEqual(original.Spec, fresh.Spec) || !reflect.DeepEqual(original.Annotations, fresh.Annotations) {
			return errConflict
		}
		current = &fresh
	}
}

func (s *Service) writePerson(ctx context.Context, h *v1.Human, change directoryChange) error {
	m := change.After
	newHuman := h == nil
	if newHuman {
		h = &v1.Human{ObjectMeta: metav1.ObjectMeta{Name: m.Human, Namespace: s.Namespace, Labels: s.labels(), Annotations: map[string]string{directoryKey: s.Directory.Issuer()}},
			Spec: v1.HumanSpec{IdentitySource: &v1.IdentitySourceSpec{Issuer: s.Directory.Issuer(), Subject: m.UserID}}}
	}
	h.Spec.DisplayName = m.Name
	h.Spec.PermissionLevel = m.Level
	h.Spec.AccessibleTeams, h.Spec.AccessibleWorkers = m.Teams, m.Workers
	h.Annotations[departmentKey] = strconv.FormatInt(m.DepartmentID, 10)
	h.Annotations[leaderKey] = strconv.FormatBool(m.Leader)
	h.Annotations[positionKey] = m.Position
	if newHuman || !m.Active || h.Suspended() || change.Action == "transfer" {
		h.Annotations[epochKey] = randomID()
	}
	if m.Active {
		delete(h.Annotations, v1.HumanSuspended)
	} else {
		h.Annotations[v1.HumanSuspended] = "true"
	}
	// Never carry dormant elevated capabilities into a future L2 assignment.
	if m.Level == 3 {
		h.Spec.Capabilities = nil
	}
	if newHuman {
		return s.Client.Create(ctx, h)
	}
	return s.Client.Update(ctx, h)
}

func (s *Service) apply(ctx context.Context, p *plan) error {
	// Claim the resource version before the first Human write. If this
	// process exits mid-sync, another preview can resume after the bound.
	until := s.now().Add(6 * time.Minute)
	p.state.ApplyingUntil = &until
	p.state.Incomplete = true
	p.state.PendingRules = p.Rules
	p.state.Issuer = s.Directory.Issuer()
	if err := s.save(ctx, p.secret, p.state); err != nil {
		return err
	}
	for i, change := range p.Changes {
		if err := s.applyPerson(ctx, p.humans[change.After.Human], change); err != nil {
			p.state.ApplyingUntil = nil
			child, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if saveErr := s.save(child, p.secret, p.state); saveErr != nil {
				return saveErr
			}
			s.audit(ctx, "organization_sync_partial", "wecom", fmt.Sprintf("applied=%d", i))
			return fmt.Errorf("已处理 %d 人，写入 %s 时失败，请重新预览并继续", i, change.After.Human)
		}
		s.audit(ctx, "organization_"+change.Action, change.After.Human, fmt.Sprintf("department=%d", change.After.DepartmentID))
	}
	now := s.now()
	// A removed department's numeric ID can later be reused. Keep access
	// across renames and moves, but never across a deletion and recreation.
	epochs := make(map[int64]string, len(p.Departments))
	for _, dept := range p.Departments {
		epoch := p.state.DepartmentEpochs[dept.ID]
		if epoch == "" {
			epoch = randomID()
		}
		epochs[dept.ID] = epoch
	}
	state := organizationState{Issuer: s.Directory.Issuer(), Departments: p.Departments, Rules: p.Rules, SyncedAt: &now, DepartmentEpochs: epochs}
	if err := s.save(ctx, p.secret, state); err != nil {
		return err
	}
	s.audit(ctx, "organization_sync", "wecom", fmt.Sprintf("active=%d changes=%d", p.Total, len(p.Changes)))
	return nil
}

func (s *Service) syncDirectory(w http.ResponseWriter, r *http.Request) {
	if s.Directory == nil {
		fail(w, 503, "未配置企业微信")
		return
	}
	var req struct {
		Rules              []Rule `json:"rules"`
		Revision           string `json:"revision"`
		ConfirmOffboarding bool   `json:"confirmOffboarding"`
	}
	if !input(w, r, &req) {
		return
	}
	if !s.syncMu.TryLock() {
		fail(w, 409, "组织正在同步")
		return
	}
	defer s.syncMu.Unlock()
	p, err := s.preview(r.Context(), req.Rules)
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errStore) {
			writeFailure(w, err)
			return
		}
		fail(w, 502, err.Error())
		return
	}
	if strings.HasSuffix(r.URL.Path, "/preview") {
		send(w, p)
		return
	}
	if req.Revision == "" || req.Revision != p.Revision {
		writeFailure(w, errConflict)
		return
	}
	if len(p.Issues) > 0 || p.NeedsConfirmation && !req.ConfirmOffboarding {
		fail(w, 409, "请先解决预览问题并确认停用或部门移除")
		return
	}
	if err := s.apply(r.Context(), p); err != nil {
		fail(w, 409, err.Error())
		return
	}
	send(w, p)
}

func (s *Service) automaticSync(ctx context.Context) error {
	if !s.syncMu.TryLock() {
		return errConflict
	}
	defer s.syncMu.Unlock()
	var state organizationState
	record, err := s.read(ctx, "directory", "wecom", &state)
	if err != nil {
		return err
	}
	if s.Directory == nil || state.Issuer != s.Directory.Issuer() || state.SyncedAt == nil || state.Incomplete {
		return errors.New("a complete reviewed directory sync is required")
	}
	blocked := func(reason string) error {
		// Save a generic notice once, without any third-party response or
		// PII. CAS prevents a failed timer overwriting a newer manual sync.
		if state.SyncNotice != reason {
			state.SyncNotice = reason
			child, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.save(child, record, state); err != nil {
				return err
			}
		}
		return errors.New(reason)
	}
	p, err := s.preview(ctx, nil)
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errStore) {
			return err
		}
		return blocked("定时同步未完成，请检查企业微信应用权限及网络并重新预览。")
	}
	// Disappearance from the app's visible range is not proof of resignation.
	// A changed or incomplete scope requires a fresh reviewed preview.
	if p.state.SyncedAt == nil || p.state.Incomplete || len(p.Issues) > 0 || len(p.Removed) > 0 {
		return blocked("定时同步发现组织或授权异常，请先预览并确认部门和成员变更。")
	}
	for _, change := range p.Changes {
		if change.missing {
			return blocked("定时同步发现有成员不再可见，请核对应用可见范围和离职名单。")
		}
	}
	return s.apply(ctx, p)
}
