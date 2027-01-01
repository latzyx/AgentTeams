package enterprise

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	_ "modernc.org/sqlite"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func userCtx(level int) context.Context {
	return context.WithValue(context.Background(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{
		Role:                 "human",
		Username:             "user",
		HumanPermissionLevel: level,
	})
}

func listHumans(t *testing.T, k8s client.Client) []v1beta1.Human {
	t.Helper()
	var list v1beta1.HumanList
	if err := k8s.List(context.Background(), &list, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func findHuman(humans []v1beta1.Human, name string) *v1beta1.Human {
	for i := range humans {
		if humans[i].Name == name {
			return &humans[i]
		}
	}
	return nil
}

func TestSyncSourceCRUDAndCredentials(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)

	input := SyncSourceInput{
		ID:          "hr-im",
		Name:        "企业微信部门",
		Kind:        SyncKindIM,
		Provider:    "mock",
		Options:     map[string]string{"rootDepartmentId": "1"},
		Credentials: map[string]string{"token": "top-secret-value"},
		Scope:       SyncScope{DepartmentIDs: []string{"1", "2"}, IncludeDisabled: true},
		Schedule:    SyncSchedule{IntervalSeconds: 3600},
	}
	view, err := svc.CreateSyncSource(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if view.ID != "hr-im" || view.Kind != SyncKindIM || view.Provider != "mock" || !view.Enabled {
		t.Fatalf("unexpected view: %+v", view)
	}
	if !view.CredentialsSet["token"] || len(view.CredentialFields) != 1 || view.CredentialFields[0] != "token" {
		t.Fatalf("credential metadata wrong: %+v", view)
	}
	if view.Revision == "" || view.CreatedAt == "" {
		t.Fatalf("missing revision/timestamps: %+v", view)
	}
	rawView, _ := json.Marshal(view)
	if strings.Contains(string(rawView), "top-secret-value") {
		t.Fatalf("credential leaked in view: %s", rawView)
	}
	state, err := svc.store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawState, _ := json.Marshal(state)
	if strings.Contains(string(rawState), "top-secret-value") {
		t.Fatalf("credential persisted in state: %s", rawState)
	}
	stored, err := svc.Secrets.Get(ctx, syncSecretRef("hr-im"))
	if err != nil || !strings.Contains(stored, "top-secret-value") {
		t.Fatalf("credential not stored in secret store: %q %v", stored, err)
	}

	if _, err := svc.CreateSyncSource(ctx, input); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("duplicate create: %v", err)
	}

	list, err := svc.ListSyncSources(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "hr-im" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := svc.GetSyncSource(ctx, "missing"); err == nil || errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("missing get: %v", err)
	}

	// Update keeps the stored credential when "***" is sent and rotates the
	// revision; stale revisions conflict.
	update := input
	update.Name = "企业微信部门（更新）"
	update.Revision = view.Revision
	update.Credentials = map[string]string{"token": "***"}
	updated, err := svc.UpdateSyncSource(ctx, "hr-im", update)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "企业微信部门（更新）" || updated.Revision == view.Revision {
		t.Fatalf("update did not apply: %+v", updated)
	}
	stored, err = svc.Secrets.Get(ctx, syncSecretRef("hr-im"))
	if err != nil || !strings.Contains(stored, "top-secret-value") {
		t.Fatalf("*** did not keep credential: %q %v", stored, err)
	}
	if _, err := svc.UpdateSyncSource(ctx, "hr-im", update); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("stale revision: %v", err)
	}

	// Changing kind/provider is rejected.
	change := update
	change.Revision = updated.Revision
	change.Kind = SyncKindAPI
	change.Provider = "http"
	change.Options = map[string]string{"url": "https://example.com/dir"}
	if _, err := svc.UpdateSyncSource(ctx, "hr-im", change); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("provider change: %v", err)
	}

	// Empty credential clears the field and removes the secret.
	clearInput := update
	clearInput.Revision = updated.Revision
	clearInput.Credentials = map[string]string{"token": ""}
	cleared, err := svc.UpdateSyncSource(ctx, "hr-im", clearInput)
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared.CredentialFields) != 0 {
		t.Fatalf("credential fields not cleared: %+v", cleared)
	}
	if _, err := svc.Secrets.Get(ctx, syncSecretRef("hr-im")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret not deleted: %v", err)
	}

	if err := svc.DeleteSyncSource(ctx, "hr-im", "stale"); err == nil || errorStatus(t, err) != http.StatusConflict {
		t.Fatalf("delete stale revision: %v", err)
	}
	if err := svc.DeleteSyncSource(ctx, "hr-im", cleared.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetSyncSource(ctx, "hr-im"); err == nil || errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("get after delete: %v", err)
	}
	if err := svc.DeleteSyncSource(ctx, "hr-im", ""); err == nil || errorStatus(t, err) != http.StatusNotFound {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestSyncSourceValidation(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	badCases := []SyncSourceInput{
		{ID: "Bad_ID", Kind: SyncKindIM, Provider: "mock"},
		{Kind: "unknown", Provider: "mock"},
		{Kind: SyncKindIM, Provider: "nope"},
		{Kind: SyncKindIM, Provider: "wecom", Credentials: map[string]string{"corpId": "corp"}},
		{Kind: SyncKindAPI, Provider: "http"},
		{Kind: SyncKindAPI, Provider: "http", Options: map[string]string{"url": "ftp://example.com"}},
		{Kind: SyncKindDatabase, Provider: "postgres", Options: map[string]string{"departmentsQuery": "select 1", "usersQuery": "select 1"}},
		{Kind: SyncKindIM, Provider: "mock", Schedule: SyncSchedule{IntervalSeconds: -1}},
		{Kind: SyncKindIM, Provider: "mock", Credentials: map[string]string{"bad key": "x"}},
	}
	for i, input := range badCases {
		if _, err := svc.CreateSyncSource(ctx, input); err == nil || errorStatus(t, err) != http.StatusBadRequest {
			t.Fatalf("case %d expected 400, got %v", i, err)
		}
	}

	// Mock provider is rejected outside explicit mock mode.
	prod := NewService(Config{Enabled: true}, NewMemoryStore(), nil, "default", "")
	if _, err := prod.CreateSyncSource(ctx, SyncSourceInput{Kind: SyncKindIM, Provider: "mock"}); err == nil || errorStatus(t, err) != http.StatusBadRequest {
		t.Fatalf("mock provider without mock mode: %v", err)
	}
}

func TestSyncSourceMockIMRunPreviewAndApply(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
	_, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:       "mock-im",
		Kind:     SyncKindIM,
		Provider: "mock",
	})
	if err != nil {
		t.Fatal(err)
	}

	preview, err := svc.RunSyncSource(ctx, "mock-im", SyncTriggerManual, "admin", true)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Status != SyncStatusPreview || !preview.DryRun {
		t.Fatalf("unexpected preview: %+v", preview)
	}
	if len(preview.Diff.DepartmentsAdded) != 3 || len(preview.Diff.Changes) != 3 {
		t.Fatalf("unexpected preview diff: %+v", preview.Diff)
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 0 || len(org.Members) != 0 {
		t.Fatalf("preview mutated state: %+v", org)
	}
	if humans := listHumans(t, k8s); len(humans) != 0 {
		t.Fatalf("preview created humans: %d", len(humans))
	}
	runs, err := svc.ListSyncRuns(ctx, "mock-im")
	if err != nil || len(runs) != 0 {
		t.Fatalf("preview should not record runs: %+v %v", runs, err)
	}

	run, err := svc.RunSyncSource(ctx, "mock-im", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != SyncStatusSucceeded || run.DryRun || run.Departments != 3 || run.Members != 3 {
		t.Fatalf("unexpected run: %+v", run)
	}
	if len(run.Diff.DepartmentsAdded) != 3 || len(run.Diff.Changes) != 3 {
		t.Fatalf("unexpected run diff: %+v", run.Diff)
	}
	for _, change := range run.Diff.Changes {
		if change.Action != "create" || change.After.SourceID != "mock-im" || !change.After.Active {
			t.Fatalf("unexpected change: %+v", change)
		}
	}
	org, err = svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 3 || len(org.Members) != 3 {
		t.Fatalf("org not applied: %+v", org)
	}
	for _, d := range org.Departments {
		if d.ID < syncDepartmentIDBase {
			t.Fatalf("source department id below reserved range: %+v", d)
		}
	}
	for _, m := range org.Members {
		if m.SourceID != "mock-im" || !m.Active || m.Phase != "Active" || m.PermissionLevel != 3 {
			t.Fatalf("unexpected member: %+v", m)
		}
		if !strings.HasPrefix(m.Human, "sync-") {
			t.Fatalf("unexpected human name: %s", m.Human)
		}
	}
	humans := listHumans(t, k8s)
	if len(humans) != 3 {
		t.Fatalf("expected 3 humans, got %d", len(humans))
	}
	for _, m := range org.Members {
		h := findHuman(humans, m.Human)
		if h == nil {
			t.Fatalf("human %s missing", m.Human)
		}
		if h.Spec.IdentitySource == nil || h.Spec.IdentitySource.Issuer != "mock-im" || h.Spec.IdentitySource.Subject != m.UserID {
			t.Fatalf("unexpected identity source: %+v for %+v", h.Spec.IdentitySource, m)
		}
		if h.Spec.Note != "sync:mock-im:"+m.UserID {
			t.Fatalf("unexpected note: %q", h.Spec.Note)
		}
	}
	view, err := svc.GetSyncSource(ctx, "mock-im")
	if err != nil {
		t.Fatal(err)
	}
	if view.LastStatus != SyncStatusSucceeded || view.LastRunAt == "" || view.LastRun == nil || view.LastRun.ID != run.ID {
		t.Fatalf("source metadata not updated: %+v", view)
	}

	// Second run is a no-op.
	preview2, err := svc.RunSyncSource(ctx, "mock-im", SyncTriggerManual, "admin", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview2.Diff.DepartmentsAdded) != 0 || len(preview2.Diff.DepartmentsUpdated) != 0 ||
		len(preview2.Diff.DepartmentsRemoved) != 0 || len(preview2.Diff.Changes) != 0 {
		t.Fatalf("second preview should be empty: %+v", preview2.Diff)
	}
	run2, err := svc.RunSyncSource(ctx, "mock-im", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(run2.Diff.Changes) != 0 {
		t.Fatalf("second run should not change: %+v", run2.Diff)
	}
	runs, err = svc.ListSyncRuns(ctx, "mock-im")
	if err != nil || len(runs) != 2 || runs[0].ID != run2.ID || runs[1].ID != run.ID {
		t.Fatalf("run history wrong: %+v %v", runs, err)
	}

	// Scope filtering: only department 2 and its descendants.
	_, err = svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:       "scoped-im",
		Kind:     SyncKindIM,
		Provider: "mock",
		Scope:    SyncScope{DepartmentIDs: []string{"2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scopedRun, err := svc.RunSyncSource(ctx, "scoped-im", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if scopedRun.Departments != 1 || scopedRun.Members != 1 {
		t.Fatalf("scoped sync counts wrong: %+v", scopedRun)
	}
	var onlyMember Member
	for _, change := range scopedRun.Diff.Changes {
		onlyMember = change.After
	}
	if onlyMember.UserID != "lin" || onlyMember.SourceID != "scoped-im" {
		t.Fatalf("scoped member wrong: %+v", onlyMember)
	}

	// Unknown scope department fails the fetch/validation and records a failed run.
	_, err = svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:       "bad-scope",
		Kind:     SyncKindIM,
		Provider: "mock",
		Scope:    SyncScope{DepartmentIDs: []string{"999"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunSyncSource(ctx, "bad-scope", SyncTriggerManual, "admin", false); err == nil || errorStatus(t, err) != http.StatusBadGateway {
		t.Fatalf("bad scope run: %v", err)
	}
	badView, err := svc.GetSyncSource(ctx, "bad-scope")
	if err != nil {
		t.Fatal(err)
	}
	if badView.LastStatus != SyncStatusFailed || badView.LastError == "" {
		t.Fatalf("failed run metadata missing: %+v", badView)
	}
	badRuns, err := svc.ListSyncRuns(ctx, "bad-scope")
	if err != nil || len(badRuns) != 1 || badRuns[0].Status != SyncStatusFailed || badRuns[0].Error == "" {
		t.Fatalf("failed run not recorded: %+v %v", badRuns, err)
	}
}

// fakeSyncProvider is an in-process provider used to test extensibility,
// diffs, rules, scheduling and concurrency.
type fakeSyncProvider struct {
	kind     string
	provider string

	mu       sync.Mutex
	dir      *SyncDirectory
	fetches  int
	fetchErr error
}

func (f *fakeSyncProvider) Kind() string     { return f.kind }
func (f *fakeSyncProvider) Provider() string { return f.provider }

func (f *fakeSyncProvider) Validate(_ *SyncSource, creds map[string]string) error {
	if strings.TrimSpace(creds["secret"]) == "" {
		return fmt.Errorf("missing secret credential")
	}
	return nil
}

func (f *fakeSyncProvider) Fetch(_ context.Context, _ *SyncSource, _ map[string]string) (*SyncDirectory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return cloneTestDirectory(f.dir), nil
}

func (f *fakeSyncProvider) setDir(dir *SyncDirectory) {
	f.mu.Lock()
	f.dir = cloneTestDirectory(dir)
	f.mu.Unlock()
}

func cloneTestDirectory(dir *SyncDirectory) *SyncDirectory {
	if dir == nil {
		return &SyncDirectory{}
	}
	out := &SyncDirectory{
		Departments: append([]SyncDepartment(nil), dir.Departments...),
		Users:       make([]SyncUser, 0, len(dir.Users)),
	}
	for _, u := range dir.Users {
		cp := u
		cp.DepartmentIDs = append([]string(nil), u.DepartmentIDs...)
		out.Users = append(out.Users, cp)
	}
	return out
}

func TestSyncSourceExtensibleProviderDiffRulesAndOffboarding(t *testing.T) {
	ctx := context.Background()
	svc, k8s := testService(t)
	fake := &fakeSyncProvider{kind: SyncKindIM, provider: "fake-sync-test", dir: &SyncDirectory{
		Departments: []SyncDepartment{
			{ExternalID: "A", Name: "总部", Order: 1},
			{ExternalID: "B", ParentExternalID: "A", Name: "研发", Order: 2},
		},
		Users: []SyncUser{
			{ExternalID: "u1", Name: "Alice", DepartmentIDs: []string{"A"}, MainDepartment: "A", Position: "工程师", Active: true},
			{ExternalID: "u2", Name: "Bob", DepartmentIDs: []string{"B"}, MainDepartment: "B", Position: "运营", Active: true},
			{ExternalID: "u4", Name: "Dave", DepartmentIDs: []string{"B"}, MainDepartment: "B", Active: true},
		},
	}}
	RegisterSyncProvider(fake)

	_, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "fake-src",
		Name:        "测试源",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.RunSyncSource(ctx, "fake-src", SyncTriggerManual, "admin", false); err != nil {
		t.Fatal(err)
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 2 || len(org.Members) != 3 {
		t.Fatalf("initial sync wrong: %+v", org)
	}
	var hqID, devID int
	for _, d := range org.Departments {
		switch d.Name {
		case "总部":
			hqID = d.ID
		case "研发":
			devID = d.ID
		}
	}
	if hqID == 0 || devID == 0 || hqID == devID {
		t.Fatalf("department ids not mapped: %+v", org.Departments)
	}
	var daveHuman string
	for _, m := range org.Members {
		if m.UserID == "u4" {
			daveHuman = m.Human
		}
	}

	// Configure a department rule granting level 2 + team-x to 总部.
	svc.stateMu.Lock()
	state, err := svc.store.Load(ctx)
	if err != nil {
		svc.stateMu.Unlock()
		t.Fatal(err)
	}
	state.Rules = []Rule{{DepartmentID: hqID, Teams: []string{"team-x"}}}
	if err := svc.saveState(ctx, state); err != nil {
		svc.stateMu.Unlock()
		t.Fatal(err)
	}
	svc.stateMu.Unlock()

	// Directory changes: 总部 renamed, 研发 removed, u1 updated, u2
	// transferred to 总部, u3 added, u4 removed.
	fake.setDir(&SyncDirectory{
		Departments: []SyncDepartment{
			{ExternalID: "A", Name: "总部（新）", Order: 1},
		},
		Users: []SyncUser{
			{ExternalID: "u1", Name: "Alice", DepartmentIDs: []string{"A"}, MainDepartment: "A", Position: "高级工程师", Active: true},
			{ExternalID: "u2", Name: "Bob", DepartmentIDs: []string{"A"}, MainDepartment: "A", Position: "运营", Active: true},
			{ExternalID: "u3", Name: "Carol", DepartmentIDs: []string{"A"}, MainDepartment: "A", Active: true},
		},
	})

	preview, err := svc.RunSyncSource(ctx, "fake-src", SyncTriggerManual, "admin", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Diff.DepartmentsUpdated) != 1 || preview.Diff.DepartmentsUpdated[0].Name != "总部（新）" ||
		len(preview.Diff.DepartmentsRemoved) != 1 || preview.Diff.DepartmentsRemoved[0].ID != devID {
		t.Fatalf("unexpected department diff: %+v", preview.Diff)
	}
	actions := map[string]string{}
	for _, change := range preview.Diff.Changes {
		actions[change.After.UserID] = change.Action
	}
	if actions["u1"] != "update" || actions["u2"] != "transfer" || actions["u3"] != "create" || actions["u4"] != "missing" {
		t.Fatalf("unexpected member actions: %+v", actions)
	}

	run, err := svc.RunSyncSource(ctx, "fake-src", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != SyncStatusSucceeded || run.Departments != 1 || run.Members != 3 {
		t.Fatalf("unexpected apply run: %+v", run)
	}
	org, err = svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 1 || org.Departments[0].ID != hqID || org.Departments[0].Name != "总部（新）" {
		t.Fatalf("departments not reconciled: %+v", org.Departments)
	}
	membersByUser := map[string]Member{}
	for _, m := range org.Members {
		membersByUser[m.UserID] = m
	}
	if len(membersByUser) != 4 {
		t.Fatalf("expected 3 active + 1 suspended member: %+v", org.Members)
	}
	if m := membersByUser["u1"]; !m.Active || m.Position != "高级工程师" || m.PermissionLevel != 2 || len(m.Teams) != 1 || m.Teams[0] != "team-x" {
		t.Fatalf("u1 not updated with rule: %+v", m)
	}
	if m := membersByUser["u2"]; !m.Active || m.DepartmentID != hqID || m.PermissionLevel != 2 || len(m.Teams) != 1 {
		t.Fatalf("u2 not transferred with rule: %+v", m)
	}
	if m := membersByUser["u3"]; !m.Active || m.Phase != "Active" || m.PermissionLevel != 2 {
		t.Fatalf("u3 not created with rule: %+v", m)
	}
	if m := membersByUser["u4"]; m.Active || m.Phase != "Suspended" {
		t.Fatalf("u4 not suspended: %+v", m)
	}

	humans := listHumans(t, k8s)
	if len(humans) != 3 {
		t.Fatalf("expected 3 active humans after offboarding, got %d", len(humans))
	}
	if findHuman(humans, daveHuman) != nil {
		t.Fatalf("offboarded human %s still exists", daveHuman)
	}
	h := findHuman(humans, membersByUser["u2"].Human)
	if h == nil || len(h.Spec.AccessibleTeams) != 1 || h.Spec.AccessibleTeams[0] != "team-x" || h.Spec.PermissionLevel != 2 {
		t.Fatalf("u2 human not updated: %+v", h)
	}
	// u4 remapped under ui isn't created as active; verify suspended member's
	// generated human is absent.
	if findHuman(humans, membersByUser["u4"].Human) != nil {
		t.Fatalf("suspended u4 human should be deleted")
	}
}

func TestSyncSourceHTTPProviderMappingAndErrors(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)

	mux := http.NewServeMux()
	writeAuthJSON := func(w http.ResponseWriter, r *http.Request, body any) {
		if r.Header.Get("Authorization") != "Bearer api-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	var failUsers bool
	var failMu sync.Mutex
	mux.HandleFunc("/deps", func(w http.ResponseWriter, r *http.Request) {
		writeAuthJSON(w, r, []map[string]any{
			{"dept_code": "D1", "parent_code": "", "title": "总部", "seq": 1},
			{"dept_code": "D2", "parent_code": "D1", "title": "研发", "seq": 2},
		})
	})
	mux.HandleFunc("/users", func(w http.ResponseWriter, r *http.Request) {
		failMu.Lock()
		fail := failUsers
		failMu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeAuthJSON(w, r, []map[string]any{
			{"uid": "u1", "full_name": "张伟", "dept_codes": []string{"D1", "D2"}, "primary_dept": "D2", "role_title": "工程师", "is_mgr": true, "enabled": true},
			{"uid": "u2", "full_name": "李娜", "dept_codes": []string{"D1"}, "primary_dept": "D1", "enabled": false},
		})
	})
	mux.HandleFunc("/combined", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"payload": map[string]any{
				"org": map[string]any{"units": []map[string]any{
					{"id": "X1", "parentId": "", "name": "Only", "order": 1},
				}},
				"staff": []map[string]any{
					{"id": "x1", "name": "Solo", "departmentIds": "X1", "leader": true, "active": true},
				},
			},
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	mapping := SyncMapping{
		DepartmentID:       "dept_code",
		DepartmentParentID: "parent_code",
		DepartmentName:     "title",
		DepartmentOrder:    "seq",
		UserID:             "uid",
		UserName:           "full_name",
		UserDepartments:    "dept_codes",
		UserMainDepartment: "primary_dept",
		UserPosition:       "role_title",
		UserLeader:         "is_mgr",
		UserActive:         "enabled",
	}
	_, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:       "api-src",
		Kind:     SyncKindAPI,
		Provider: "http",
		Options: map[string]string{
			"departmentsUrl": server.URL + "/deps",
			"usersUrl":       server.URL + "/users",
			"timeoutSeconds": "5",
		},
		Credentials: map[string]string{"token": "api-secret"},
		Mapping:     mapping,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunSyncSource(ctx, "api-src", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.Departments != 2 || run.Members != 1 {
		t.Fatalf("expected 2 departments and 1 active user: %+v", run)
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 2 || len(org.Members) != 1 {
		t.Fatalf("org wrong: %+v", org)
	}
	m := org.Members[0]
	if m.UserID != "u1" || m.Name != "张伟" || m.Position != "工程师" || !m.Leader || m.PermissionLevel != 3 || !m.Active {
		t.Fatalf("mapped member wrong: %+v", m)
	}

	// Wrong credentials -> upstream 401 -> 502 and a failed run record.
	view, err := svc.GetSyncSource(ctx, "api-src")
	if err != nil {
		t.Fatal(err)
	}
	update := SyncSourceInput{
		Kind:        SyncKindAPI,
		Provider:    "http",
		Options:     view.Options,
		Credentials: map[string]string{"token": "wrong"},
		Mapping:     view.Mapping,
		Revision:    view.Revision,
	}
	if _, err := svc.UpdateSyncSource(ctx, "api-src", update); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunSyncSource(ctx, "api-src", SyncTriggerManual, "admin", false); err == nil || errorStatus(t, err) != http.StatusBadGateway {
		t.Fatalf("wrong token run: %v", err)
	}
	runs, err := svc.ListSyncRuns(ctx, "api-src")
	if err != nil || len(runs) != 2 || runs[0].Status != SyncStatusFailed {
		t.Fatalf("failed run not recorded: %+v %v", runs, err)
	}

	// Upstream 500 also fails cleanly.
	failMu.Lock()
	failUsers = true
	failMu.Unlock()
	if _, err := svc.RunSyncSource(ctx, "api-src", SyncTriggerManual, "admin", false); err == nil || errorStatus(t, err) != http.StatusBadGateway {
		t.Fatalf("upstream failure: %v", err)
	}

	// Single-endpoint mode with JSON paths.
	_, err = svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:       "api-combined",
		Kind:     SyncKindAPI,
		Provider: "http",
		Options: map[string]string{
			"url":             server.URL + "/combined",
			"departmentsPath": "payload.org.units",
			"usersPath":       "payload.staff",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	combinedRun, err := svc.RunSyncSource(ctx, "api-combined", SyncTriggerManual, "admin", true)
	if err != nil {
		t.Fatal(err)
	}
	if combinedRun.Departments != 1 || combinedRun.Members != 1 || len(combinedRun.Diff.Changes) != 1 {
		t.Fatalf("combined preview wrong: %+v", combinedRun)
	}
}

func TestSyncSourceSQLProviderWithSQLite(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)

	dbPath := filepath.Join(t.TempDir(), "sync.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`CREATE TABLE departments (id TEXT PRIMARY KEY, parent_id TEXT, name TEXT, sort_order INTEGER)`,
		`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT, dept_ids TEXT, main_dept TEXT, position TEXT, is_leader INTEGER, active INTEGER)`,
		`INSERT INTO departments VALUES ('d1','','总部',1)`,
		`INSERT INTO departments VALUES ('d2','d1','研发',2)`,
		`INSERT INTO users VALUES ('u1','张三','["d1","d2"]','d2','工程师',1,1)`,
		`INSERT INTO users VALUES ('u2','李四','d1','d1','运营',0,0)`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("setup %s: %v", stmt, err)
		}
	}
	_ = db.Close()

	RegisterSyncProvider(&sqlSyncProvider{providerName: "sqlite-sync-test", driverName: "sqlite"})
	_, err = svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "db-src",
		Kind:        SyncKindDatabase,
		Provider:    "sqlite-sync-test",
		Options:     map[string]string{"departmentsQuery": "SELECT id, parent_id, name, sort_order FROM departments", "usersQuery": "SELECT id, name, dept_ids, main_dept, position, is_leader, active FROM users", "timeoutSeconds": "5"},
		Credentials: map[string]string{"dsn": dbPath},
		Mapping: SyncMapping{
			DepartmentID:       "id",
			DepartmentParentID: "parent_id",
			DepartmentName:     "name",
			DepartmentOrder:    "sort_order",
			UserID:             "id",
			UserName:           "name",
			UserDepartments:    "dept_ids",
			UserMainDepartment: "main_dept",
			UserPosition:       "position",
			UserLeader:         "is_leader",
			UserActive:         "active",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunSyncSource(ctx, "db-src", SyncTriggerManual, "admin", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.Departments != 2 || run.Members != 1 {
		t.Fatalf("unexpected sql run: %+v", run)
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 2 || len(org.Members) != 1 {
		t.Fatalf("sql org wrong: %+v", org)
	}
	m := org.Members[0]
	if m.UserID != "u1" || m.Name != "张三" || m.Position != "工程师" || !m.Leader || !m.Active {
		t.Fatalf("mapped sql member wrong: %+v", m)
	}
	parentFound := false
	for _, d := range org.Departments {
		if d.Name == "研发" {
			parentFound = d.ParentID >= syncDepartmentIDBase
		}
	}
	if !parentFound {
		t.Fatalf("sql department parent not mapped: %+v", org.Departments)
	}

	// Broken query fails with 502.
	_, err = svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "db-bad",
		Kind:        SyncKindDatabase,
		Provider:    "sqlite-sync-test",
		Options:     map[string]string{"departmentsQuery": "SELECT * FROM nope", "usersQuery": "SELECT * FROM nope"},
		Credentials: map[string]string{"dsn": dbPath},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunSyncSource(ctx, "db-bad", SyncTriggerManual, "admin", false); err == nil || errorStatus(t, err) != http.StatusBadGateway {
		t.Fatalf("broken query run: %v", err)
	}

	// DSN builders for the built-in drivers.
	pg := &sqlSyncProvider{providerName: "postgres", driverName: "pgx"}
	pgCfg := &SyncSource{Options: map[string]string{
		"departmentsQuery": "SELECT 1", "usersQuery": "SELECT 1",
		"host": "db.local", "database": "corp", "user": "alice", "port": "5433", "sslmode": "require",
	}}
	pgCreds := map[string]string{"password": "p@ss"}
	if err := pg.Validate(pgCfg, pgCreds); err != nil {
		t.Fatal(err)
	}
	pgDSN, err := pg.buildDSN(pgCfg, pgCreds)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(pgDSN)
	if err != nil || u.Scheme != "postgres" || u.Host != "db.local:5433" || u.Path != "/corp" ||
		u.Query().Get("sslmode") != "require" || u.User.Username() != "alice" {
		t.Fatalf("unexpected postgres dsn: %s (%v)", pgDSN, err)
	}
	if pw, _ := u.User.Password(); pw != "p@ss" {
		t.Fatalf("postgres dsn password wrong: %q", pw)
	}
	my := &sqlSyncProvider{providerName: "mysql", driverName: "mysql"}
	myCfg := &SyncSource{Options: map[string]string{
		"departmentsQuery": "SELECT 1", "usersQuery": "SELECT 1",
		"host": "db.local", "database": "corp", "user": "bob", "port": "3307",
	}}
	myCreds := map[string]string{"password": "secret"}
	if err := my.Validate(myCfg, myCreds); err != nil {
		t.Fatal(err)
	}
	myDSN, err := my.buildDSN(myCfg, myCreds)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(myDSN, "bob:secret@tcp(db.local:3307)/corp") {
		t.Fatalf("unexpected mysql dsn: %s", myDSN)
	}
	// A DSN in credentials bypasses host/user requirements.
	if err := my.Validate(&SyncSource{Options: map[string]string{"departmentsQuery": "SELECT 1", "usersQuery": "SELECT 1"}}, map[string]string{"dsn": "user:pass@tcp(db:3306)/corp"}); err != nil {
		t.Fatalf("dsn validation: %v", err)
	}
}

func TestSyncSourceLegacySyncPreservesSourceData(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	fake := &fakeSyncProvider{kind: SyncKindIM, provider: "fake-legacy-test", dir: &SyncDirectory{
		Departments: []SyncDepartment{{ExternalID: "x1", Name: "外部部门"}},
		Users:       []SyncUser{{ExternalID: "xuser", Name: "外部成员", DepartmentIDs: []string{"x1"}, MainDepartment: "x1", Active: true}},
	}}
	RegisterSyncProvider(fake)
	if _, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "legacy-src",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunSyncSource(ctx, "legacy-src", SyncTriggerManual, "admin", false); err != nil {
		t.Fatal(err)
	}
	before, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Departments) != 1 || len(before.Members) != 1 {
		t.Fatalf("source org wrong: %+v", before)
	}

	// Legacy WeCom sync should not offboard source-managed members or remove
	// their departments.
	plan, err := svc.Preview(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.NeedsConfirmation {
		t.Fatalf("legacy preview should not require confirmation for source members: %+v", plan)
	}
	if _, err := svc.Sync(ctx, plan.Revision, nil, false); err != nil {
		t.Fatal(err)
	}
	after, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Departments) != 4 || len(after.Members) != 4 {
		t.Fatalf("legacy sync did not preserve source data: %+v", after)
	}
	foundSourceMember := false
	for _, m := range after.Members {
		if m.UserID == "xuser" && m.SourceID == "legacy-src" && m.Active {
			foundSourceMember = true
		}
	}
	if !foundSourceMember {
		t.Fatalf("source member lost after legacy sync: %+v", after.Members)
	}
	plan2, err := svc.Preview(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan2.Changes) != 0 || plan2.NeedsConfirmation {
		t.Fatalf("legacy preview oscillates: %+v", plan2)
	}
}

func TestSyncSourceSchedule(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	fake := &fakeSyncProvider{kind: SyncKindIM, provider: "fake-sched-test", dir: &SyncDirectory{
		Departments: []SyncDepartment{{ExternalID: "d1", Name: "部门"}},
		Users:       []SyncUser{{ExternalID: "u1", Name: "用户", DepartmentIDs: []string{"d1"}, MainDepartment: "d1", Active: true}},
	}}
	RegisterSyncProvider(fake)
	enabled := true
	if _, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "sched-src",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s"},
		Enabled:     &enabled,
		Schedule:    SyncSchedule{IntervalSeconds: 90},
	}); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if _, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "disabled-src",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s"},
		Enabled:     &disabled,
		Schedule:    SyncSchedule{IntervalSeconds: 30},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "manual-src",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s"},
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	ran, err := svc.RunDueSyncSources(ctx, now)
	if err != nil || ran != 1 {
		t.Fatalf("first due run: ran=%d err=%v", ran, err)
	}
	runs, err := svc.ListSyncRuns(ctx, "sched-src")
	if err != nil || len(runs) != 1 || runs[0].Trigger != SyncTriggerSchedule || runs[0].Status != SyncStatusSucceeded {
		t.Fatalf("scheduled run wrong: %+v %v", runs, err)
	}
	ran, err = svc.RunDueSyncSources(ctx, now.Add(30*time.Second))
	if err != nil || ran != 0 {
		t.Fatalf("early due run: ran=%d err=%v", ran, err)
	}
	ran, err = svc.RunDueSyncSources(ctx, now.Add(120*time.Second))
	if err != nil || ran != 1 {
		t.Fatalf("second due run: ran=%d err=%v", ran, err)
	}
	runs, _ = svc.ListSyncRuns(ctx, "sched-src")
	if len(runs) != 2 {
		t.Fatalf("expected two scheduled runs, got %d", len(runs))
	}
	if _, err := svc.ListSyncRuns(ctx, "disabled-src"); err != nil {
		t.Fatal(err)
	}
}

func TestSyncSourceConcurrentRuns(t *testing.T) {
	ctx := context.Background()
	svc, _ := testService(t)
	fake := &fakeSyncProvider{kind: SyncKindIM, provider: "fake-conc-test", dir: &SyncDirectory{
		Departments: []SyncDepartment{{ExternalID: "d1", Name: "部门"}},
		Users:       []SyncUser{{ExternalID: "u1", Name: "用户", DepartmentIDs: []string{"d1"}, MainDepartment: "d1", Active: true}},
	}}
	RegisterSyncProvider(fake)
	if _, err := svc.CreateSyncSource(ctx, SyncSourceInput{
		ID:          "conc-src",
		Kind:        SyncKindIM,
		Provider:    fake.provider,
		Credentials: map[string]string{"secret": "s"},
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 6)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.RunSyncSource(ctx, "conc-src", SyncTriggerManual, "admin", i%2 == 0)
			errCh <- err
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := svc.RunSyncSource(ctx, "conc-src", SyncTriggerManual, "admin", false)
		errCh <- err
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent run failed: %v", err)
		}
	}
	org, err := svc.Organization(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(org.Departments) != 1 || len(org.Members) != 1 {
		t.Fatalf("concurrent state wrong: %+v", org)
	}
}

func TestSyncSourceHTTPContract(t *testing.T) {
	svc, _ := testService(t)
	h := NewHandler(svc)

	do := func(method, target, body string, caller context.Context, pathValues map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		if caller != nil {
			req = req.WithContext(caller)
		}
		for k, v := range pathValues {
			req.SetPathValue(k, v)
		}
		switch {
		case strings.HasSuffix(target, "/sync") && method == http.MethodPost:
			h.RunSyncSource(rec, req)
		case strings.HasSuffix(target, "/preview") && method == http.MethodPost:
			h.PreviewSyncSource(rec, req)
		case strings.HasSuffix(target, "/runs"):
			h.SyncSourceRuns(rec, req)
		case target == "/api/v1/enterprise/sync-sources" && method == http.MethodGet:
			h.SyncSources(rec, req)
		case target == "/api/v1/enterprise/sync-sources" && method == http.MethodPost:
			h.CreateSyncSource(rec, req)
		case method == http.MethodGet:
			h.SyncSource(rec, req)
		case method == http.MethodPut:
			h.UpdateSyncSource(rec, req)
		case method == http.MethodDelete:
			h.DeleteSyncSource(rec, req)
		default:
			t.Fatalf("unhandled test route %s %s", method, target)
		}
		return rec
	}

	if rec := do(http.MethodGet, "/api/v1/enterprise/sync-sources", "", userCtx(2), nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin list allowed: %d %s", rec.Code, rec.Body.String())
	}

	createBody := `{"id":"handler-src","name":"Handler","kind":"im","provider":"mock","credentials":{"token":"top-secret"},"schedule":{"intervalSeconds":3600}}`
	rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources", createBody, adminCtx(), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "top-secret") {
		t.Fatalf("credential leaked in HTTP response: %s", rec.Body.String())
	}
	var view SyncSourceView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.ID != "handler-src" || !view.CredentialsSet["token"] {
		t.Fatalf("unexpected create view: %+v", view)
	}

	if rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources", createBody, adminCtx(), nil); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate create: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/api/v1/enterprise/sync-sources", `{"kind":"im"}`, adminCtx(), nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad create: %d %s", rec.Code, rec.Body.String())
	}

	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources", "", adminCtx(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var list []SyncSourceView
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list body: %s (%v)", rec.Body.String(), err)
	}

	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources/handler-src", "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources/missing", "", adminCtx(), map[string]string{"id": "missing"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing get: %d %s", rec.Code, rec.Body.String())
	}

	updateBody := fmt.Sprintf(`{"name":"Handler 2","kind":"im","provider":"mock","revision":%q}`, view.Revision)
	rec = do(http.MethodPut, "/api/v1/enterprise/sync-sources/handler-src", updateBody, adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	var updated SyncSourceView
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Handler 2" || updated.Revision == view.Revision {
		t.Fatalf("update result wrong: %+v", updated)
	}

	rec = do(http.MethodPost, "/api/v1/enterprise/sync-sources/handler-src/preview", "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body.String())
	}
	var preview SyncRun
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil || preview.Status != SyncStatusPreview || !preview.DryRun {
		t.Fatalf("preview body: %s (%v)", rec.Body.String(), err)
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources/handler-src/runs", "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("runs after preview: %d %s", rec.Code, rec.Body.String())
	}

	rec = do(http.MethodPost, "/api/v1/enterprise/sync-sources/handler-src/sync", `{}`, adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync: %d %s", rec.Code, rec.Body.String())
	}
	var run SyncRun
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil || run.Status != SyncStatusSucceeded {
		t.Fatalf("sync body: %s (%v)", rec.Body.String(), err)
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources/handler-src/runs", "", adminCtx(), map[string]string{"id": "handler-src"})
	var runs []SyncRun
	if err := json.Unmarshal(rec.Body.Bytes(), &runs); err != nil || len(runs) != 1 {
		t.Fatalf("runs body: %s (%v)", rec.Body.String(), err)
	}

	rec = do(http.MethodDelete, "/api/v1/enterprise/sync-sources/handler-src?revision=stale", "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale delete: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodDelete, "/api/v1/enterprise/sync-sources/handler-src?revision="+updated.Revision, "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodGet, "/api/v1/enterprise/sync-sources/handler-src", "", adminCtx(), map[string]string{"id": "handler-src"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get after delete: %d %s", rec.Code, rec.Body.String())
	}
}
