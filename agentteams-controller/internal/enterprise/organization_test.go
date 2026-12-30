package enterprise

import (
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise/wecom"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func departmentGrants() []Rule {
	return []Rule{{DepartmentID: 2, Teams: []string{"finance", "finance"}}, {DepartmentID: 3, Workers: []string{"design"}}}
}

func TestDirectoryPreviewIsBoundedScopedAndIdempotent(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	for _, rules := range [][]Rule{
		{{DepartmentID: 2, Teams: []string{"finance"}, Workers: []string{"design"}}},
		{{DepartmentID: 3, Workers: []string{"other"}}},
		{{DepartmentID: 3, Workers: []string{"design"}}, {DepartmentID: 3, Teams: []string{"finance"}}},
		{{DepartmentID: 44, Workers: []string{"design"}}},
	} {
		if p := f.preview(rules); len(p.Issues) == 0 {
			t.Errorf("accepted invalid grants %+v", rules)
		}
	}
	p := f.preview(departmentGrants())
	if p.Total != 2 || len(p.Changes) != 2 || p.NeedsConfirmation {
		t.Fatalf("bad first sync %+v", p)
	}
	var list v1.HumanList
	if err := f.svc.Reader.List(ctx, &list); err != nil || len(list.Items) != 1 {
		t.Fatal("preview changed persisted Humans")
	}
	f.source.directory.Members[0].Name = "updated"
	f.call("POST", "/organization/sync", "admin", map[string]any{"revision": p.Revision, "rules": departmentGrants()}, 409)
	f.sync(departmentGrants())
	a, b := f.human("alice"), f.human("bob")
	if a.Spec.PermissionLevel != 2 || !slices.Equal(a.Spec.AccessibleTeams, []string{"finance"}) || len(a.Spec.AccessibleWorkers) != 0 || a.Spec.IdentitySource.Subject != "alice" || a.Annotations[leaderKey] != "true" || a.Labels[v1.LabelController] != "controller-a" {
		t.Fatalf("wrong team grant %+v", a)
	}
	if b.Spec.PermissionLevel != 3 || !slices.Equal(b.Spec.AccessibleWorkers, []string{"design"}) || len(b.Spec.AccessibleTeams) != 0 || memberDepartment(b) != 3 || b.Status.InitialPassword != "" {
		t.Fatalf("subdepartment inherited access %+v", b)
	}
	if p := f.sync(nil); len(p.Changes) != 0 {
		t.Fatalf("non-idempotent changes %+v", p.Changes)
	}
	if a.ResourceVersion != f.human("alice").ResourceVersion {
		t.Fatal("unchanged employee was rewritten")
	}
	if err := f.svc.Reader.List(ctx, &list); err != nil || len(list.Items) != 3 {
		t.Fatal("duplicate Human")
	}
	out := f.call("GET", "/organization", "admin", nil, 200).Body.String()
	if strings.Contains(out, "local admin") || strings.Contains(out, "initialPassword") || strings.Contains(out, "session-epoch") {
		t.Fatal("unsafe organization view")
	}
	f.source.directory.Members[0].DepartmentID = 3
	p = f.sync(nil)
	if len(p.Changes) != 1 || p.Changes[0].Action != "transfer" {
		t.Fatalf("transfer not detected %+v", p)
	}
	moved := f.human("alice")
	if moved.Name != a.Name || memberDepartment(moved) != 3 || len(moved.Spec.AccessibleTeams) != 0 || !slices.Equal(moved.Spec.AccessibleWorkers, []string{"design"}) {
		t.Fatal("transfer retained old grants")
	}
	f.sync([]Rule{})
	if len(f.human("alice").Spec.AccessibleWorkers) != 0 {
		t.Fatal("removed rule still granted access")
	}
}

func TestSyncRetriesStatusOnlyAndKeepsPendingRules(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.sync(departmentGrants())
	normalized := departmentGrants()
	normalized[0].Workers = []string{}
	normalized[1].Teams = []string{}
	if p := f.preview(normalized); len(p.Changes) != 0 {
		t.Fatal("empty lists must not trigger permission changes")
	}
	f.source.directory.Members[0].Position = "会计"
	p, err := f.svc.preview(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.activate("alice")
	if err := f.svc.apply(ctx, p); err != nil {
		t.Fatal(err)
	}
	if h := f.human("alice"); h.Annotations[positionKey] != "会计" || h.Status.Phase != "Active" {
		t.Fatalf("status-only conflict lost data %+v", h)
	}

	// Change the second account after planning. The first write succeeds,
	// but the second must stop at the concurrent administrator decision.
	rules := []Rule{{DepartmentID: 3, Teams: []string{"finance"}}}
	p, err = f.svc.preview(ctx, rules)
	if err != nil || len(p.Changes) != 2 {
		t.Fatalf("plan %+v %v", p, err)
	}
	other := f.human("bob")
	other.Spec.PermissionLevel = 1
	other.Spec.AccessibleWorkers = nil
	if err := f.svc.Client.Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.apply(ctx, p); err == nil || !strings.Contains(err.Error(), "已处理 1 人") {
		t.Fatalf("partial result %v", err)
	}
	if f.human("bob").Spec.PermissionLevel != 1 {
		t.Fatal("admin override lost")
	}
	if f.svc.automaticSync(ctx) == nil {
		t.Fatal("automatic resume without review")
	}
	resume, err := f.svc.preview(ctx, nil)
	if err != nil || !resume.state.Incomplete || resume.state.ApplyingUntil != nil || len(resume.Rules) != 1 || resume.Rules[0].DepartmentID != 3 || len(resume.Changes) != 0 {
		t.Fatalf("wrong recovery plan %+v %v", resume, err)
	}
	f.sync(nil)
	final, err := f.svc.orgSnapshot(ctx)
	if err != nil || final.state.Incomplete || len(final.state.PendingRules) != 0 || len(final.state.Rules) != 1 {
		t.Fatal("recovery incomplete")
	}
}

func TestMissingEmployeeRequiresReviewAndNoAutomaticMassRemoval(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	if err := f.svc.automaticSync(ctx); err == nil {
		t.Fatal("auto import before initial review")
	}
	f.sync(departmentGrants())
	f.source.err = errors.New("simulated read failure")
	f.call("POST", "/organization/preview", "admin", map[string]any{}, 502)
	f.source.err = nil
	old := f.source.directory.Members
	f.source.directory.Members = nil
	p := f.preview(nil)
	if len(p.Issues) == 0 {
		t.Fatal("empty snapshot did not block")
	}
	f.call("POST", "/organization/sync", "admin", map[string]any{"revision": p.Revision, "confirmOffboarding": true}, 409)
	f.source.directory.Members = old[:1]
	p = f.preview(nil)
	if !p.NeedsConfirmation || len(p.Changes) != 1 || p.Changes[0].Action != "missing" {
		t.Fatalf("incorrect disappearance %+v", p)
	}
	f.call("POST", "/organization/sync", "admin", map[string]any{"revision": p.Revision}, 409)
	if err := f.svc.automaticSync(ctx); err == nil {
		t.Fatal("missing employee was automatically deactivated")
	}
	notice := decode[organizationState](t, f.call("GET", "/organization", "admin", nil, 200))
	if !strings.Contains(notice.SyncNotice, "不再可见") || notice.DepartmentEpochs != nil {
		t.Fatal("missing warning or internal department metadata exposed")
	}
	if err := f.svc.automaticSync(ctx); err == nil {
		t.Fatal("unchanged problem should still be reported")
	}
	if f.human("bob").Suspended() {
		t.Fatal("incomplete source removed an employee")
	}
	f.sync(nil)
	if state := decode[organizationState](t, f.call("GET", "/organization", "admin", nil, 200)); state.SyncNotice != "" {
		t.Fatal("successful manual sync did not clear the alert")
	}
	b := f.human("bob")
	if !b.Suspended() || len(b.Spec.AccessibleWorkers) > 0 {
		t.Fatal("reviewed removal did not suspend user")
	}
	f.source.directory.Members = old
	f.sync(nil)
	if f.human("bob").Suspended() {
		t.Fatal("returning employee still suspended")
	}
	f.source.directory.Members[1].Active = false
	if err := f.svc.automaticSync(ctx); err != nil || !f.human("bob").Suspended() {
		t.Fatalf("explicit disabled status not applied: %v", err)
	}
	var h v1.Human
	if err := f.svc.Reader.Get(ctx, client.ObjectKey{Namespace: "test", Name: "local"}, &h); err != nil || h.Suspended() || h.Spec.PermissionLevel != 1 {
		t.Fatal("local admin modified")
	}
}

func TestDirectoryDoesNotAdoptOrEscalateAccounts(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	h := &v1.Human{ObjectMeta: meta(f.svc.humanName("alice")), Spec: v1.HumanSpec{PermissionLevel: 1, DisplayName: "independent"}}
	if err := f.svc.Client.Create(ctx, h); err != nil {
		t.Fatal(err)
	}
	p := f.preview(nil)
	if len(p.Issues) == 0 {
		t.Fatal("local identity collision not detected")
	}
	f.call("POST", "/organization/sync", "admin", map[string]any{"revision": p.Revision}, 409)
	if h := f.human("alice"); h.Spec.IdentitySource != nil || h.Spec.DisplayName != "independent" {
		t.Fatal("account taken over")
	}
	f.do(f.loginRequest(), 403)
}

func TestWeComLoginAndRevocation(t *testing.T) {
	f := setup(t)
	req := f.loginRequest()
	req.Header.Del("Cookie")
	f.do(req, 400)
	req = f.loginRequest()
	req.URL.RawQuery += "&state=other"
	f.do(req, 400)
	req = f.loginRequest()
	f.now = f.now.Add(5 * time.Minute)
	f.do(req, 400)
	if f.source.loginCalls != 0 {
		t.Fatal("invalid state exchanged for identity")
	}
	f.do(f.loginRequest(), 403)
	f.sync(departmentGrants())
	f.do(f.loginRequest(), 403)
	f.activate("alice")
	f.source.subject.DepartmentID = 3
	f.do(f.loginRequest(), 403)
	f.source.subject.DepartmentID = 2
	cookie := f.login()
	req = httptest.NewRequest("POST", Base+"/session/token", nil)
	req.AddCookie(cookie)
	f.do(req, 403)
	req.Header.Set("X-AgentTeams-Console", "1")
	req.Header.Set("Origin", "https://untrusted.example")
	f.do(req, 403)
	req.Header.Set("Origin", f.svc.Origin)
	result := decode[struct {
		Token   string
		Expires time.Time
	}](t, f.do(req, 200))
	if !result.Expires.Equal(f.now.Add(30*time.Minute)) || !strings.HasPrefix(result.Token, SessionPrefix) {
		t.Fatal("bad API session")
	}
	f.call("POST", "/session/token", result.Token, nil, 403)
	req = httptest.NewRequest("GET", "/controller/me", nil)
	req.Header.Set("Authorization", "Bearer "+result.Token)
	c := decode[auth.CallerIdentity](t, f.do(req, 200))
	if c.Role != auth.RoleHuman || !c.TeamMatches("finance") {
		t.Fatalf("incorrect Controller role %+v", c)
	}
	f.call("GET", "/organization", result.Token, nil, 403)
	active := f.call("GET", "/sessions", "admin", nil, 200)
	if strings.Contains(active.Body.String(), result.Token) || strings.Contains(active.Body.String(), cookie.Value) || strings.Contains(active.Body.String(), "binding") || strings.Contains(active.Body.String(), "hash") {
		t.Fatal("session secrets returned")
	}
	sessions := decode[[]session](t, active)
	if len(sessions) != 2 {
		t.Fatal("expected browser and API session")
	}
	f.call("DELETE", "/sessions/"+digest(result.Token)[:32], "admin", nil, 204)
	f.do(req, 401)
	f.call("POST", "/logout", cookie.Value, nil, 204)
	f.call("GET", "/me", cookie.Value, nil, 401)
	again := f.login()
	f.now = f.now.Add(9 * time.Hour)
	f.call("GET", "/me", again.Value, nil, 401)
	if err := f.svc.purgeSessions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list, err := f.svc.list(t.Context(), "session"); err != nil || len(list) > 0 {
		t.Fatal("expired sessions retained")
	}
}

func TestSessionTreeRevocationIsScopedToOneLogin(t *testing.T) {
	f := setup(t)
	f.sync(departmentGrants())
	f.activate("alice")
	browser, other := f.login(), f.login()
	child := decode[struct{ Token string }](t, f.call("POST", "/session/token", browser.Value, nil, 200))
	f.call("GET", "/me", child.Token, nil, 200)
	f.call("DELETE", "/sessions/"+digest(browser.Value)[:32], "admin", nil, 204)
	f.call("GET", "/me", child.Token, nil, 401)
	f.call("GET", "/me", other.Value, nil, 200)
	visible := decode[[]sessionDetails](t, f.call("GET", "/sessions", "admin", nil, 200))
	if len(visible) != 1 || visible[0].UserID != "alice" || visible[0].DisplayName != "林" || visible[0].ID != digest(other.Value)[:32] {
		t.Fatalf("unexpected active sessions %+v", visible)
	}
	f.source.directory.Members[0].DepartmentID = 3
	f.sync(nil)
	if len(decode[[]session](t, f.call("GET", "/sessions", "admin", nil, 200))) != 0 {
		t.Fatal("stale sessions still visible after transfer")
	}
	if err := f.svc.purgeSessions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if list, err := f.svc.list(t.Context(), "session"); err != nil || len(list) > 0 {
		t.Fatal("stale sessions retained")
	}
}

func TestSessionRechecksChangesAndCannotReviveAfterRehire(t *testing.T) {
	f := setup(t)
	f.sync(departmentGrants())
	f.activate("alice")
	token := f.login().Value
	f.sync([]Rule{})
	identity, err := f.svc.Authenticate(t.Context(), token)
	if err != nil || identity.TeamMatches("finance") || identity.HumanPermissionLevel != 3 {
		t.Fatalf("cached grant survived: %v %+v", err, identity)
	}
	f.source.directory.Members[0].DepartmentID = 3
	f.sync(nil)
	f.call("GET", "/me", token, nil, 401)
	f.source.subject = f.source.directory.Members[0]
	token = f.login().Value
	f.source.directory.Members[0].Active = false
	f.sync(nil)
	f.call("GET", "/me", token, nil, 401)
	if _, err = auth.ResolveHumanIdentity(t.Context(), f.svc.Client, "test", f.human("alice"), "@alice:example.test"); err == nil {
		t.Fatal("suspended Matrix login permitted")
	}
	f.source.directory.Members[0].Active = true
	f.sync(nil)
	f.call("GET", "/me", token, nil, 401)
	f.call("GET", "/me", f.login().Value, nil, 200)
}

func TestDirectoryProblemBlocksWrites(t *testing.T) {
	f := setup(t)
	f.sync(nil)
	f.source.directory = wecom.Directory{Departments: f.source.directory.Departments, Members: f.source.directory.Members[:1], Issues: []string{"ambiguous primary department"}}
	p := f.preview(nil)
	f.call("POST", "/organization/sync", "admin", map[string]any{"revision": p.Revision, "confirmOffboarding": true}, 409)
	if f.human("bob").Suspended() {
		t.Fatal("ambiguity silently removed a member")
	}
}
