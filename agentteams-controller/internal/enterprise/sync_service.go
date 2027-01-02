package enterprise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	syncMaxRuns             = 100
	syncMaxTimeSeconds      = 30 * 24 * 3600
	syncMaxErrorLength      = 500
	syncMaxCredentialFields = 32
	syncMaxOptions          = 64
	syncMaxScopeDepts       = 1000
	// syncDepartmentIDBase keeps multi-source department ids clear of the
	// small numeric ids used by legacy WeCom sync/API department rules.
	syncDepartmentIDBase = 1000000
)

var (
	syncSourceIDRegexp      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	syncCredentialKeyRegexp = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	syncOptionKeyRegexp     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
)

// ---------- Sync source configuration CRUD ----------

// ListSyncSources lists all configured sources in redacted view.
func (s *Service) ListSyncSources(ctx context.Context) ([]SyncSourceView, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(state.SyncSources))
	for id := range state.SyncSources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]SyncSourceView, 0, len(ids))
	for _, id := range ids {
		src := state.SyncSources[id]
		if src == nil {
			continue
		}
		out = append(out, syncSourceView(src, lastSyncRunFor(state, id)))
	}
	return out, nil
}

// GetSyncSource returns one redacted source view.
func (s *Service) GetSyncSource(ctx context.Context, id string) (*SyncSourceView, error) {
	if !syncSourceIDRegexp.MatchString(id) {
		return nil, errorf(http.StatusBadRequest, "同步源 ID 无效")
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	src := state.SyncSources[id]
	if src == nil {
		return nil, errorf(http.StatusNotFound, "同步源不存在")
	}
	view := syncSourceView(src, lastSyncRunFor(state, id))
	return &view, nil
}

// CreateSyncSource creates a configured sync source. Credential values are
// stored in SecretStore and never returned or written to the state document.
func (s *Service) CreateSyncSource(ctx context.Context, input SyncSourceInput) (_ *SyncSourceView, outErr error) {
	owner, err := s.acquireSyncGuard(ctx, "source-create")
	if err != nil {
		return nil, err
	}
	defer s.completeSyncGuard(ctx, owner, &outErr)
	id := strings.TrimSpace(input.ID)
	if id == "" {
		id = "src-" + randomHexID(6)
	}
	if !syncSourceIDRegexp.MatchString(id) {
		return nil, errorf(http.StatusBadRequest, "同步源 ID 只能包含小写字母、数字和连字符，且长度不超过 64")
	}
	creds, err := mergeSyncCredentials(nil, input.Credentials)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	src := &SyncSource{
		ID:        id,
		Enabled:   true,
		CreatedAt: now,
		UpdatedAt: now,
		Revision:  randomHexID(8),
	}
	if input.Enabled != nil {
		src.Enabled = *input.Enabled
	}
	if err := s.applySyncInput(src, input, creds, nil); err != nil {
		return nil, err
	}
	src.CredentialFields = syncCredentialFields(creds)

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkSyncOwner(state, owner); err != nil {
		return nil, err
	}
	if state.SyncSources == nil {
		state.SyncSources = map[string]*SyncSource{}
	}
	if state.SyncSources[id] != nil {
		return nil, errorf(http.StatusConflict, "同步源已存在")
	}
	state.SyncSources[id] = cloneSyncSource(src)
	if err := checkStateCapacity(state); err != nil {
		return nil, err
	}
	if err := s.storeSyncCredentials(ctx, id, creds); err != nil {
		return nil, errorf(http.StatusInternalServerError, "保存同步源凭据失败：%v", err)
	}
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	view := syncSourceView(src, nil)
	return &view, nil
}

// UpdateSyncSource updates an existing source. Credentials merge with the
// stored values (omitted keep, empty deletes, "***" keeps).
func (s *Service) UpdateSyncSource(ctx context.Context, id string, input SyncSourceInput) (_ *SyncSourceView, outErr error) {
	owner, err := s.acquireSyncGuard(ctx, "source-update")
	if err != nil {
		return nil, err
	}
	defer s.completeSyncGuard(ctx, owner, &outErr)
	if !syncSourceIDRegexp.MatchString(id) {
		return nil, errorf(http.StatusBadRequest, "同步源 ID 无效")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkSyncOwner(state, owner); err != nil {
		return nil, err
	}
	existing := state.SyncSources[id]
	if existing == nil {
		return nil, errorf(http.StatusNotFound, "同步源不存在")
	}
	if rev := strings.TrimSpace(input.Revision); rev != "" && rev != existing.Revision {
		return nil, errorf(http.StatusConflict, "同步源配置已变化，请刷新后重试")
	}
	if strings.TrimSpace(input.Kind) == "" {
		input.Kind = existing.Kind
	}
	if strings.TrimSpace(input.Provider) == "" {
		input.Provider = existing.Provider
	}
	if !strings.EqualFold(strings.TrimSpace(input.Kind), existing.Kind) ||
		!strings.EqualFold(strings.TrimSpace(input.Provider), existing.Provider) {
		return nil, errorf(http.StatusConflict, "已存在的同步源不能修改 kind/provider")
	}
	oldCreds, err := s.loadSyncCredentials(ctx, id)
	if err != nil {
		return nil, errorf(http.StatusInternalServerError, "读取同步源凭据失败：%v", err)
	}
	creds, err := mergeSyncCredentials(oldCreds, input.Credentials)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	updated := &SyncSource{
		ID:            existing.ID,
		Enabled:       existing.Enabled,
		CreatedAt:     existing.CreatedAt,
		UpdatedAt:     now,
		Revision:      randomHexID(8),
		LastAttemptAt: existing.LastAttemptAt,
		LastRunAt:     existing.LastRunAt,
		LastStatus:    existing.LastStatus,
		LastError:     existing.LastError,
	}
	if input.Enabled != nil {
		updated.Enabled = *input.Enabled
	}
	if err := s.applySyncInput(updated, input, creds, existing); err != nil {
		return nil, err
	}
	updated.CredentialFields = syncCredentialFields(creds)

	state.SyncSources[id] = cloneSyncSource(updated)
	if err := checkStateCapacity(state); err != nil {
		return nil, err
	}
	if err := s.storeSyncCredentials(ctx, id, creds); err != nil {
		return nil, errorf(http.StatusInternalServerError, "保存同步源凭据失败：%v", err)
	}
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	view := syncSourceView(updated, lastSyncRunFor(state, id))
	return &view, nil
}

// DeleteSyncSource removes a source configuration and its stored credentials.
// Already-synced departments and members are left in place; a subsequent sync
// of another source or the legacy organization sync reconciles them.
func (s *Service) DeleteSyncSource(ctx context.Context, id, revision string) (outErr error) {
	owner, err := s.acquireSyncGuard(ctx, "source-delete")
	if err != nil {
		return err
	}
	defer s.completeSyncGuard(ctx, owner, &outErr)
	if !syncSourceIDRegexp.MatchString(id) {
		return errorf(http.StatusBadRequest, "同步源 ID 无效")
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	if err := checkSyncOwner(state, owner); err != nil {
		return err
	}
	existing := state.SyncSources[id]
	if existing == nil {
		return errorf(http.StatusNotFound, "同步源不存在")
	}
	if rev := strings.TrimSpace(revision); rev != "" && rev != existing.Revision {
		return errorf(http.StatusConflict, "同步源配置已变化，请刷新后重试")
	}
	delete(state.SyncSources, id)
	if err := s.saveState(ctx, state); err != nil {
		return err
	}
	if err := s.Secrets.Delete(ctx, syncSecretRef(id)); err != nil {
		return errorf(http.StatusInternalServerError, "清理同步源凭据失败：%v", err)
	}
	return nil
}

// ListSyncRuns returns the recorded runs for a source, newest first.
func (s *Service) ListSyncRuns(ctx context.Context, sourceID string) ([]SyncRun, error) {
	if !syncSourceIDRegexp.MatchString(sourceID) {
		return nil, errorf(http.StatusBadRequest, "同步源 ID 无效")
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	if state.SyncSources[sourceID] == nil {
		return nil, errorf(http.StatusNotFound, "同步源不存在")
	}
	runs := make([]SyncRun, 0)
	for i := len(state.SyncRuns) - 1; i >= 0; i-- {
		if state.SyncRuns[i].SourceID == sourceID {
			runs = append(runs, cloneSyncRun(state.SyncRuns[i]))
		}
	}
	return runs, nil
}

// applySyncInput normalizes and validates the shared create/update body fields
// onto dst. old is the previous source (nil on create) for provider checks.
func (s *Service) applySyncInput(dst *SyncSource, input SyncSourceInput, creds map[string]string, old *SyncSource) error {
	_ = old
	dst.Name = strings.TrimSpace(input.Name)
	if len(dst.Name) > 128 {
		return errorf(http.StatusBadRequest, "同步源名称过长")
	}
	kind := strings.ToLower(strings.TrimSpace(input.Kind))
	provider := strings.ToLower(strings.TrimSpace(input.Provider))
	if kind == "" {
		return errorf(http.StatusBadRequest, "kind 不能为空")
	}
	if provider == "" {
		return errorf(http.StatusBadRequest, "provider 不能为空")
	}
	switch kind {
	case SyncKindIM, SyncKindDatabase, SyncKindAPI:
	default:
		return errorf(http.StatusBadRequest, "kind 必须为 im、database 或 api")
	}
	p, ok := lookupSyncProvider(kind, provider)
	if !ok {
		return errorf(http.StatusBadRequest, "不支持的同步源类型：%s/%s", kind, provider)
	}
	if kind == SyncKindIM && provider == "mock" && !s.cfg.MockMode {
		return errorf(http.StatusBadRequest, "mock 同步源仅在模拟模式下可用")
	}
	options, err := cleanSyncOptions(input.Options)
	if err != nil {
		return err
	}
	mapping, err := cleanSyncMapping(input.Mapping)
	if err != nil {
		return err
	}
	scope, err := cleanSyncScope(input.Scope)
	if err != nil {
		return err
	}
	if input.Schedule.IntervalSeconds < 0 || input.Schedule.IntervalSeconds > syncMaxTimeSeconds {
		return errorf(http.StatusBadRequest, "schedule.intervalSeconds 必须为 0 或 1-%d 的整数", syncMaxTimeSeconds)
	}
	dst.Kind = kind
	dst.Provider = provider
	dst.Options = options
	dst.Mapping = mapping
	dst.Scope = scope
	dst.Schedule = input.Schedule
	if err := p.Validate(dst, creds); err != nil {
		return errorf(http.StatusBadRequest, "%s", err.Error())
	}
	return nil
}

func cleanSyncOptions(in map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > syncMaxOptions {
		return nil, errorf(http.StatusBadRequest, "options 字段过多")
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if !syncOptionKeyRegexp.MatchString(key) {
			return nil, errorf(http.StatusBadRequest, "options 字段名无效：%s", key)
		}
		if len(v) > 16384 {
			return nil, errorf(http.StatusBadRequest, "options.%s 过长", key)
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func cleanSyncMapping(in SyncMapping) (SyncMapping, error) {
	fields := []*string{
		&in.DepartmentID, &in.DepartmentParentID, &in.DepartmentName, &in.DepartmentOrder,
		&in.UserID, &in.UserName, &in.UserDepartments, &in.UserMainDepartment,
		&in.UserPosition, &in.UserLeader, &in.UserActive,
	}
	for _, f := range fields {
		*f = strings.TrimSpace(*f)
		if len(*f) > 128 {
			return SyncMapping{}, errorf(http.StatusBadRequest, "mapping 字段路径过长")
		}
	}
	return in, nil
}

func cleanSyncScope(in SyncScope) (SyncScope, error) {
	ids := cleanIDList(in.DepartmentIDs)
	if len(ids) > syncMaxScopeDepts {
		return SyncScope{}, errorf(http.StatusBadRequest, "scope.departmentIds 数量过多")
	}
	for _, id := range ids {
		if len(id) > 128 {
			return SyncScope{}, errorf(http.StatusBadRequest, "scope.departmentIds 项过长")
		}
	}
	return SyncScope{DepartmentIDs: ids, IncludeDisabled: in.IncludeDisabled}, nil
}

func mergeSyncCredentials(oldCreds, input map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(oldCreds)+len(input))
	for k, v := range oldCreds {
		out[k] = v
	}
	for k, v := range input {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if !syncCredentialKeyRegexp.MatchString(key) {
			return nil, errorf(http.StatusBadRequest, "凭据字段名无效：%s", key)
		}
		value := strings.TrimSpace(v)
		switch {
		case value == "***":
			// Redacted round-trip: keep the existing value.
			if _, ok := out[key]; !ok {
				return nil, errorf(http.StatusBadRequest, "凭据 %s 尚未配置", key)
			}
		case value == "":
			delete(out, key)
		default:
			if len(value) > 4096 {
				return nil, errorf(http.StatusBadRequest, "凭据 %s 过长", key)
			}
			out[key] = value
		}
	}
	if len(out) > syncMaxCredentialFields {
		return nil, errorf(http.StatusBadRequest, "凭据字段过多")
	}
	return out, nil
}

func syncCredentialFields(creds map[string]string) []string {
	fields := make([]string, 0, len(creds))
	for k := range creds {
		fields = append(fields, k)
	}
	sort.Strings(fields)
	return fields
}

func (s *Service) loadSyncCredentials(ctx context.Context, id string) (map[string]string, error) {
	raw, err := s.Secrets.Get(ctx, syncSecretRef(id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var creds map[string]string
	if err := json.Unmarshal([]byte(raw), &creds); err != nil {
		return nil, err
	}
	if creds == nil {
		creds = map[string]string{}
	}
	return creds, nil
}

func (s *Service) storeSyncCredentials(ctx context.Context, id string, creds map[string]string) error {
	if len(creds) == 0 {
		return s.Secrets.Delete(ctx, syncSecretRef(id))
	}
	raw, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	return s.Secrets.Put(ctx, syncSecretRef(id), string(raw))
}

func syncSourceView(src *SyncSource, lastRun *SyncRun) SyncSourceView {
	cp := cloneSyncSource(src)
	fields := append([]string(nil), src.CredentialFields...)
	if fields == nil {
		fields = []string{}
	}
	set := make(map[string]bool, len(fields))
	for _, f := range fields {
		set[f] = true
	}
	view := SyncSourceView{
		SyncSource:     *cp,
		CredentialsSet: set,
	}
	view.CredentialFields = fields
	if lastRun != nil {
		run := cloneSyncRun(*lastRun)
		view.LastRun = &run
	}
	return view
}

func cloneSyncSource(src *SyncSource) *SyncSource {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Options != nil {
		cp.Options = make(map[string]string, len(src.Options))
		for k, v := range src.Options {
			cp.Options[k] = v
		}
	}
	if src.CredentialFields != nil {
		cp.CredentialFields = append([]string(nil), src.CredentialFields...)
	}
	if src.Scope.DepartmentIDs != nil {
		cp.Scope.DepartmentIDs = append([]string(nil), src.Scope.DepartmentIDs...)
	}
	return &cp
}

func emptySyncDiff() SyncDiff {
	return SyncDiff{
		DepartmentsAdded:   []Department{},
		DepartmentsUpdated: []Department{},
		DepartmentsRemoved: []Department{},
		Changes:            []Change{},
	}
}

func cloneSyncRun(run SyncRun) SyncRun {
	cp := run
	cp.Diff.DepartmentsAdded = append([]Department{}, run.Diff.DepartmentsAdded...)
	cp.Diff.DepartmentsUpdated = append([]Department{}, run.Diff.DepartmentsUpdated...)
	cp.Diff.DepartmentsRemoved = append([]Department{}, run.Diff.DepartmentsRemoved...)
	cp.Diff.Changes = append([]Change{}, run.Diff.Changes...)
	if cp.Diff.DepartmentsAdded == nil {
		cp.Diff.DepartmentsAdded = []Department{}
	}
	if cp.Diff.DepartmentsUpdated == nil {
		cp.Diff.DepartmentsUpdated = []Department{}
	}
	if cp.Diff.DepartmentsRemoved == nil {
		cp.Diff.DepartmentsRemoved = []Department{}
	}
	if cp.Diff.Changes == nil {
		cp.Diff.Changes = []Change{}
	}
	return cp
}

func lastSyncRunFor(state *State, sourceID string) *SyncRun {
	if state == nil {
		return nil
	}
	for i := len(state.SyncRuns) - 1; i >= 0; i-- {
		if state.SyncRuns[i].SourceID == sourceID {
			run := cloneSyncRun(state.SyncRuns[i])
			return &run
		}
	}
	return nil
}

func appendSyncRun(state *State, run SyncRun) {
	state.SyncRuns = append(state.SyncRuns, cloneSyncRun(run))
	if len(state.SyncRuns) > syncMaxRuns {
		state.SyncRuns = append([]SyncRun(nil), state.SyncRuns[len(state.SyncRuns)-syncMaxRuns:]...)
	}
}

// ---------- Sync execution ----------

// RunSyncSource fetches the configured source and applies the resulting
// directory to the enterprise organization. With dryRun it only computes and
// returns the diff (status "preview") without writing state or Human CRs.
func (s *Service) RunSyncSource(ctx context.Context, id, trigger, actor string, dryRun bool) (_ *SyncRun, outErr error) {
	if !syncSourceIDRegexp.MatchString(id) {
		return nil, errorf(http.StatusBadRequest, "同步源 ID 无效")
	}
	if strings.TrimSpace(trigger) == "" {
		trigger = SyncTriggerManual
	}
	var owner string
	attempted := false
	if !dryRun {
		var err error
		owner, err = s.acquireSyncGuard(ctx, "source-sync")
		if err != nil {
			return nil, err
		}
		defer s.finishIdentitySync(ctx, owner, &attempted, &outErr)
	}

	snapshot, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	source := snapshot.SyncSources[id]
	if source == nil {
		return nil, errorf(http.StatusNotFound, "同步源不存在")
	}
	srcCopy := cloneSyncSource(source)
	started := time.Now().UTC()
	run := &SyncRun{
		ID:        "run-" + randomHexID(8),
		SourceID:  id,
		Trigger:   trigger,
		DryRun:    dryRun,
		Actor:     actor,
		StartedAt: started.Format(time.RFC3339),
		Diff:      emptySyncDiff(),
	}
	recordFailure := func(err error) (*SyncRun, error) {
		finished := time.Now().UTC()
		run.Status = SyncStatusFailed
		run.Error = err.Error()
		run.FinishedAt = finished.Format(time.RFC3339)
		run.DurationMs = finished.Sub(started).Milliseconds()
		if !dryRun {
			s.recordSyncFailure(ctx, id, *run)
		}
		return run, err
	}

	provider, ok := lookupSyncProvider(srcCopy.Kind, srcCopy.Provider)
	if !ok {
		return recordFailure(errorf(http.StatusBadRequest, "不支持的同步源类型：%s/%s", srcCopy.Kind, srcCopy.Provider))
	}
	if srcCopy.Kind == SyncKindIM && srcCopy.Provider == "mock" && !s.cfg.MockMode {
		return recordFailure(errorf(http.StatusBadRequest, "mock 同步源仅在模拟模式下可用"))
	}
	creds, err := s.loadSyncCredentials(ctx, id)
	if err != nil {
		return recordFailure(errorf(http.StatusInternalServerError, "读取同步源凭据失败：%v", err))
	}
	if err := provider.Validate(srcCopy, creds); err != nil {
		return recordFailure(errorf(http.StatusBadRequest, "%s", err.Error()))
	}
	raw, err := provider.Fetch(ctx, srcCopy, creds)
	if err != nil {
		return recordFailure(errorf(http.StatusBadGateway, "读取同步源数据失败：%v", err))
	}
	dir, err := normalizeSyncDirectory(raw, srcCopy)
	if err != nil {
		return recordFailure(errorf(http.StatusBadGateway, "同步源数据无效：%v", err))
	}

	// Compute the plan against a fresh state snapshot under stateMu, then
	// release the lock before external Human CR writes.
	s.stateMu.Lock()
	state, err := s.store.Load(ctx)
	if err != nil {
		s.stateMu.Unlock()
		return recordFailure(err)
	}
	latest := state.SyncSources[id]
	if latest == nil {
		s.stateMu.Unlock()
		return recordFailure(errorf(http.StatusNotFound, "同步源不存在"))
	}
	if latest.Revision != srcCopy.Revision {
		s.stateMu.Unlock()
		return recordFailure(errorf(http.StatusConflict, "同步源配置已变化，请重新执行"))
	}
	if !dryRun {
		if err := checkSyncOwner(state, owner); err != nil {
			s.stateMu.Unlock()
			return recordFailure(err)
		}
	}
	plan := computeSyncPlan(state, latest, dir)
	if !dryRun {
		proposed := cloneState(state)
		proposed.Departments = plan.departments
		proposed.Members = append([]Member(nil), plan.members...)
		for i := range proposed.Members {
			if proposed.Members[i].SourceID != id {
				continue
			}
			if proposed.Members[i].Active {
				proposed.Members[i].Phase = "Active"
			} else {
				proposed.Members[i].Phase = "Suspended"
			}
		}
		if proposed.SyncDepartmentIDs == nil {
			proposed.SyncDepartmentIDs = map[string]map[string]int{}
		}
		proposed.SyncDepartmentIDs[id] = plan.mapping
		future := *run
		future.Status = SyncStatusSucceeded
		future.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		future.DurationMs = 99999999999999 // reserve room for a large duration
		future.Departments = plan.departmentsCount
		future.Members = plan.membersCount
		future.Diff = plan.diff
		proposed.SyncedAt = future.FinishedAt
		futureSource := proposed.SyncSources[id]
		futureSource.LastAttemptAt, futureSource.LastRunAt = run.StartedAt, future.FinishedAt
		futureSource.LastStatus, futureSource.LastError = SyncStatusSucceeded, ""
		appendSyncRun(proposed, future)
		if err := checkStateCapacity(proposed); err != nil {
			s.stateMu.Unlock()
			return recordFailure(err)
		}
	}
	s.stateMu.Unlock()

	if dryRun {
		finished := time.Now().UTC()
		run.Status = SyncStatusPreview
		run.FinishedAt = finished.Format(time.RFC3339)
		run.DurationMs = finished.Sub(started).Milliseconds()
		run.Departments = plan.departmentsCount
		run.Members = plan.membersCount
		run.Diff = plan.diff
		return run, nil
	}

	// Apply Human CR changes outside stateMu.
	if len(plan.changes) > 0 && s.client == nil {
		return recordFailure(errorf(http.StatusServiceUnavailable, "集群客户端不可用"))
	}
	attempted = len(plan.changes) > 0
	for _, change := range plan.changes {
		m := change.After
		if !m.Active {
			if err := s.deleteHuman(ctx, m.Human); err != nil {
				return recordFailure(errorf(http.StatusInternalServerError, "应用同步结果失败：%v", err))
			}
			continue
		}
		if err := s.upsertSyncHuman(ctx, m, latest); err != nil {
			return recordFailure(errorf(http.StatusInternalServerError, "应用同步结果失败：%v", err))
		}
	}
	for _, change := range plan.changes {
		if !change.After.Active && change.After.Human != "" {
			if err := s.revokeSessionsForUser(ctx, change.After.Human); err != nil {
				return recordFailure(errorf(http.StatusServiceUnavailable, "停用会话失败：%v", err))
			}
		}
	}
	for i := range plan.members {
		if plan.members[i].SourceID != id {
			continue
		}
		if plan.members[i].Active {
			plan.members[i].Phase = "Active"
		} else {
			plan.members[i].Phase = "Suspended"
		}
	}

	finished := time.Now().UTC()
	run.Status = SyncStatusSucceeded
	run.FinishedAt = finished.Format(time.RFC3339)
	run.DurationMs = finished.Sub(started).Milliseconds()
	run.Departments = plan.departmentsCount
	run.Members = plan.membersCount
	run.Diff = plan.diff

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err = s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkSyncOwner(state, owner); err != nil {
		return nil, err
	}
	latest = state.SyncSources[id]
	if latest == nil {
		return nil, errorf(http.StatusNotFound, "同步源不存在")
	}
	if latest.Revision != srcCopy.Revision {
		return nil, errorf(http.StatusConflict, "同步源配置已变化，请重新执行")
	}
	state.Departments = plan.departments
	state.Members = plan.members
	if state.SyncDepartmentIDs == nil {
		state.SyncDepartmentIDs = map[string]map[string]int{}
	}
	state.SyncDepartmentIDs[id] = plan.mapping
	latest.LastAttemptAt = run.StartedAt
	latest.LastRunAt = run.FinishedAt
	latest.LastStatus = SyncStatusSucceeded
	latest.LastError = ""
	state.SyncSources[id] = latest
	state.SyncedAt = run.FinishedAt
	appendSyncRun(state, *run)
	if err := s.saveState(ctx, state); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *Service) recordSyncFailure(ctx context.Context, id string, run SyncRun) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return
	}
	if src := state.SyncSources[id]; src != nil {
		src.LastAttemptAt = run.StartedAt
		src.LastRunAt = run.FinishedAt
		src.LastStatus = SyncStatusFailed
		errText := run.Error
		if len(errText) > syncMaxErrorLength {
			errText = errText[:syncMaxErrorLength]
		}
		src.LastError = errText
		state.SyncSources[id] = src
	}
	appendSyncRun(state, run)
	_ = s.saveState(ctx, state)
}

// RunDueSyncSources runs every enabled source whose schedule interval has
// elapsed. Each due source is claimed (LastAttemptAt persisted) before running
// so concurrent ticks/replicas do not double-run it.
func (s *Service) RunDueSyncSources(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC()
	state, err := s.store.Load(ctx)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0)
	for id, src := range state.SyncSources {
		if src == nil || !src.Enabled || src.Schedule.IntervalSeconds <= 0 {
			continue
		}
		if syncSourceDue(src, now) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	ran := 0
	var firstErr error
	for _, id := range ids {
		if !s.claimSyncSourceAttempt(ctx, id, now) {
			continue
		}
		ran++
		if _, err := s.RunSyncSource(ctx, id, SyncTriggerSchedule, "scheduler", false); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return ran, firstErr
}

// RunSyncLoop periodically runs due scheduled sync sources. It blocks until
// ctx is cancelled.
func (s *Service) RunSyncLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if _, err := s.RunDueSyncSources(ctx, now); err != nil {
				log.Printf("[enterprise] scheduled sync source failed: %v", err)
			}
		}
	}
}

func syncSourceDue(src *SyncSource, now time.Time) bool {
	if src == nil || src.Schedule.IntervalSeconds <= 0 {
		return false
	}
	if src.LastAttemptAt == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, src.LastAttemptAt)
	if err != nil {
		return true
	}
	return !now.Before(last.Add(time.Duration(src.Schedule.IntervalSeconds) * time.Second))
}

func (s *Service) claimSyncSourceAttempt(ctx context.Context, id string, now time.Time) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	state, err := s.store.Load(ctx)
	if err != nil {
		return false
	}
	if state.SyncOperation != nil {
		return false
	}
	src := state.SyncSources[id]
	if src == nil || !src.Enabled || src.Schedule.IntervalSeconds <= 0 || !syncSourceDue(src, now) {
		return false
	}
	src.LastAttemptAt = now.Format(time.RFC3339)
	state.SyncSources[id] = src
	return s.saveState(ctx, state) == nil
}

// ---------- Plan computation ----------

type syncPlan struct {
	departments      []Department
	members          []Member
	mapping          map[string]int
	changes          []Change
	diff             SyncDiff
	departmentsCount int
	membersCount     int
}

func computeSyncPlan(state *State, source *SyncSource, dir *SyncDirectory) *syncPlan {
	oldMapping := map[string]int{}
	if state.SyncDepartmentIDs != nil {
		for ext, id := range state.SyncDepartmentIDs[source.ID] {
			oldMapping[ext] = id
		}
	}
	maxID := syncDepartmentIDBase - 1
	track := func(id int) {
		if id > maxID {
			maxID = id
		}
	}
	for _, d := range state.Departments {
		track(d.ID)
	}
	for _, m := range state.SyncDepartmentIDs {
		for _, id := range m {
			track(id)
		}
	}

	deptsSorted := append([]SyncDepartment(nil), dir.Departments...)
	sort.Slice(deptsSorted, func(i, j int) bool { return deptsSorted[i].ExternalID < deptsSorted[j].ExternalID })
	mapping := make(map[string]int, len(deptsSorted))
	for ext, id := range oldMapping {
		mapping[ext] = id
	}
	desiredExt := make(map[string]bool, len(deptsSorted))
	for _, d := range deptsSorted {
		desiredExt[d.ExternalID] = true
		if _, ok := mapping[d.ExternalID]; !ok {
			maxID++
			mapping[d.ExternalID] = maxID
		}
	}
	desiredDepts := make([]Department, 0, len(deptsSorted))
	desiredByID := make(map[int]Department, len(deptsSorted))
	for _, d := range deptsSorted {
		id := mapping[d.ExternalID]
		parentID := 0
		if d.ParentExternalID != "" {
			if pid, ok := mapping[d.ParentExternalID]; ok {
				parentID = pid
			}
		}
		dept := Department{ID: id, ParentID: parentID, Name: d.Name, Order: d.Order}
		desiredDepts = append(desiredDepts, dept)
		desiredByID[id] = dept
	}

	oldIDSet := map[int]bool{}
	oldSourceDeptByID := map[int]Department{}
	for _, id := range oldMapping {
		oldIDSet[id] = true
	}
	for _, d := range state.Departments {
		if oldIDSet[d.ID] {
			oldSourceDeptByID[d.ID] = d
		}
	}
	diff := emptySyncDiff()
	for _, d := range desiredDepts {
		old, ok := oldSourceDeptByID[d.ID]
		if !ok {
			diff.DepartmentsAdded = append(diff.DepartmentsAdded, d)
		} else if old != d {
			diff.DepartmentsUpdated = append(diff.DepartmentsUpdated, d)
		}
	}
	removedIDs := make([]int, 0)
	for ext, id := range oldMapping {
		if !desiredExt[ext] {
			removedIDs = append(removedIDs, id)
		}
	}
	sort.Ints(removedIDs)
	for _, id := range removedIDs {
		if old, ok := oldSourceDeptByID[id]; ok {
			diff.DepartmentsRemoved = append(diff.DepartmentsRemoved, old)
		}
	}

	fullDepts := make([]Department, 0, len(state.Departments)+len(desiredDepts))
	for _, d := range state.Departments {
		if oldIDSet[d.ID] {
			continue
		}
		fullDepts = append(fullDepts, d)
	}
	fullDepts = append(fullDepts, desiredDepts...)
	sort.Slice(fullDepts, func(i, j int) bool {
		if fullDepts[i].ID != fullDepts[j].ID {
			return fullDepts[i].ID < fullDepts[j].ID
		}
		return fullDepts[i].Name < fullDepts[j].Name
	})

	oldByUser := map[string]Member{}
	otherMembers := make([]Member, 0, len(state.Members))
	for _, m := range state.Members {
		if m.SourceID == source.ID {
			oldByUser[m.UserID] = m
			continue
		}
		otherMembers = append(otherMembers, m)
	}
	desiredUsers := make(map[string]bool, len(dir.Users))
	finalSource := make([]Member, 0, len(dir.Users)+len(oldByUser))
	activeCount := 0
	for _, u := range dir.Users {
		desiredUsers[u.ExternalID] = true
		deptID := 0
		if u.MainDepartment != "" {
			deptID = mapping[u.MainDepartment]
		}
		active := u.Active && deptID != 0 && desiredByID[deptID].ID != 0
		m := Member{
			DepartmentID: deptID,
			Name:         u.Name,
			UserID:       u.ExternalID,
			Position:     u.Position,
			Leader:       u.Leader,
			Active:       active,
			SourceID:     source.ID,
		}
		if old, ok := oldByUser[u.ExternalID]; ok && old.Human != "" {
			m.Human = old.Human
		} else {
			m.Human = syncHumanName(source.ID, u.ExternalID)
		}
		if old, ok := oldByUser[u.ExternalID]; ok && old.Phase != "" {
			m.Phase = old.Phase
		} else if m.Active {
			m.Phase = "Pending"
		}
		applyRule(&m, state.Rules)
		if m.Active {
			activeCount++
		}
		finalSource = append(finalSource, m)
	}
	for _, old := range state.Members {
		if old.SourceID != source.ID || desiredUsers[old.UserID] {
			continue
		}
		inactive := old
		inactive.Active = false
		finalSource = append(finalSource, inactive)
	}
	sort.Slice(finalSource, func(i, j int) bool {
		if finalSource[i].DepartmentID != finalSource[j].DepartmentID {
			return finalSource[i].DepartmentID < finalSource[j].DepartmentID
		}
		return finalSource[i].UserID < finalSource[j].UserID
	})

	for _, after := range finalSource {
		old, existed := oldByUser[after.UserID]
		if !existed {
			if desiredUsers[after.UserID] {
				diff.Changes = append(diff.Changes, Change{Action: "create", After: after})
			}
			continue
		}
		before := old
		switch {
		case old.Active && !after.Active:
			action := "suspend"
			if !desiredUsers[after.UserID] {
				action = "missing"
			}
			diff.Changes = append(diff.Changes, Change{Action: action, Before: &before, After: after})
		case !old.Active && after.Active:
			diff.Changes = append(diff.Changes, Change{Action: "restore", Before: &before, After: after})
		case old.Active && after.Active:
			if old.DepartmentID != after.DepartmentID {
				diff.Changes = append(diff.Changes, Change{Action: "transfer", Before: &before, After: after})
			} else if !memberEqual(old, after) {
				diff.Changes = append(diff.Changes, Change{Action: "update", Before: &before, After: after})
			}
		}
	}

	fullMembers := make([]Member, 0, len(otherMembers)+len(finalSource))
	fullMembers = append(fullMembers, otherMembers...)
	fullMembers = append(fullMembers, finalSource...)
	sort.Slice(fullMembers, func(i, j int) bool {
		if fullMembers[i].DepartmentID != fullMembers[j].DepartmentID {
			return fullMembers[i].DepartmentID < fullMembers[j].DepartmentID
		}
		if fullMembers[i].UserID != fullMembers[j].UserID {
			return fullMembers[i].UserID < fullMembers[j].UserID
		}
		return fullMembers[i].SourceID < fullMembers[j].SourceID
	})

	return &syncPlan{
		departments:      fullDepts,
		members:          fullMembers,
		mapping:          mapping,
		changes:          diff.Changes,
		diff:             diff,
		departmentsCount: len(dir.Departments),
		membersCount:     activeCount,
	}
}

// ---------- Human naming and identity ----------

func syncMemberIssuer(source *SyncSource) string {
	if source.Kind == SyncKindIM && strings.EqualFold(source.Provider, "wecom") {
		return "wecom"
	}
	return source.ID
}

func (s *Service) upsertSyncHuman(ctx context.Context, m Member, source *SyncSource) error {
	note := "sync:" + source.ID + ":" + m.UserID
	return s.upsertHumanRecord(ctx, m, syncMemberIssuer(source), note)
}

func syncHumanName(sourceID, userID string) string {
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
	sum := sha256.Sum256([]byte(sourceID + "\x00" + userID))
	suffix := hex.EncodeToString(sum[:3])
	const prefix = "sync-"
	maxBase := 63 - len(prefix) - 1 - len(suffix)
	if len(name) > maxBase {
		name = strings.TrimRight(name[:maxBase], "-")
	}
	return prefix + name + "-" + suffix
}

func sourceManagedDeptIDs(state *State) map[int]bool {
	out := map[int]bool{}
	if state == nil {
		return out
	}
	for _, mapping := range state.SyncDepartmentIDs {
		for _, id := range mapping {
			out[id] = true
		}
	}
	return out
}
