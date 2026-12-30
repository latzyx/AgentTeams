package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise/wecom"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeDirectory struct {
	directory  wecom.Directory
	subject    wecom.Member
	err        error
	loginCalls int
}

func (d *fakeDirectory) Issuer() string { return "https://work.weixin.qq.com/wwtest" }
func (d *fakeDirectory) LoginURL(redirect, state string, _ bool) string {
	return "https://login.work.weixin.qq.com/?state=" + state + "&redirect_uri=" + url.QueryEscape(redirect)
}
func (d *fakeDirectory) Authenticate(_ context.Context, code string) (wecom.Member, error) {
	d.loginCalls++
	if code != "test-code" {
		return wecom.Member{}, errors.New("code rejected")
	}
	return d.subject, d.err
}
func (d *fakeDirectory) Directory(context.Context) (wecom.Directory, error) {
	return d.directory, d.err
}

type adminAuth struct{}

func (adminAuth) Authenticate(_ context.Context, token string) (*auth.CallerIdentity, error) {
	switch token {
	case "admin", "manager", "worker", "human", "team-leader":
		return &auth.CallerIdentity{Role: token, Username: token}, nil
	default:
		return nil, errors.New("denied")
	}
}

type harness struct {
	t      *testing.T
	svc    *Service
	mux    *http.ServeMux
	source *fakeDirectory
	now    time.Time
}

func meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID("uid-" + name), Labels: map[string]string{v1.LabelController: "controller-a"}}
}

func setup(t *testing.T) *harness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	worker := &v1.Worker{ObjectMeta: meta("design"), Status: v1.WorkerStatus{Phase: "Running"}}
	worker.Annotations = map[string]string{v1.WorkerAPIDomain: "design.chat.example.com"}
	other := &v1.Worker{ObjectMeta: meta("other")}
	other.Labels[v1.LabelController] = "controller-b"
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Human{}, &v1.Worker{}).WithObjects(
		&v1.Team{ObjectMeta: meta("finance")}, worker, other,
		&v1.Human{ObjectMeta: meta("local"), Spec: v1.HumanSpec{DisplayName: "local admin", PermissionLevel: 1}},
	).Build()
	d := &fakeDirectory{directory: wecom.Directory{
		Departments: []wecom.Department{{ID: 1, Name: "公司"}, {ID: 2, Name: "财务", ParentID: 1}, {ID: 3, Name: "审批", ParentID: 2}},
		Members:     []wecom.Member{{UserID: "alice", Name: "林", DepartmentID: 2, Active: true, Leader: true}, {UserID: "bob", Name: "明", DepartmentID: 3, Active: true}},
	}}
	d.subject = d.directory.Members[0]
	s := New(Config{Directory: d, Origin: "https://console.example.test", Targets: map[string]Target{}}, Dependencies{
		Client: c, Namespace: "test", Controller: "controller-a", UnifiedEntry: true, GatewayURL: "http://gateway:8080",
	})
	mux := http.NewServeMux()
	mw := s.Register(mux, auth.NewMiddleware(adminAuth{}, nil, auth.NewAuthorizer(), c, "test"))
	mux.Handle("GET /controller/me", mw.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send(w, auth.CallerFromContext(r.Context()))
	})))
	f := &harness{t: t, svc: s, mux: mux, source: d, now: time.Date(2026, 10, 1, 6, 0, 0, 0, time.UTC)}
	s.now = func() time.Time { return f.now }
	return f
}

func (f *harness) do(req *http.Request, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, req)
	if w.Code != want {
		f.t.Fatalf("%s %s: got %d want %d: %.500s", req.Method, req.URL.Path, w.Code, want, w.Body.String())
	}
	return w
}

func (f *harness) call(method, path, token string, body any, want int) *httptest.ResponseRecorder {
	f.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req := httptest.NewRequest(method, Base+path, strings.NewReader(string(raw)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return f.do(req, want)
}

func decode[T any](t *testing.T, r *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}
func (f *harness) human(uid string) *v1.Human {
	f.t.Helper()
	var h v1.Human
	if err := f.svc.Reader.Get(f.t.Context(), client.ObjectKey{Namespace: "test", Name: f.svc.humanName(uid)}, &h); err != nil {
		f.t.Fatal(err)
	}
	return &h
}

func (f *harness) sync(rules []Rule) plan {
	f.t.Helper()
	p := f.preview(rules)
	if len(p.Issues) != 0 {
		f.t.Fatal(p.Issues)
	}
	f.call("POST", "/organization/sync", "admin", map[string]any{"rules": rules, "revision": p.Revision, "confirmOffboarding": true}, 200)
	return p
}
func (f *harness) preview(rules []Rule) plan {
	f.t.Helper()
	return decode[plan](f.t, f.call("POST", "/organization/preview", "admin", map[string]any{"rules": rules}, 200))
}
func (f *harness) activate(uid string) *v1.Human {
	f.t.Helper()
	h := f.human(uid)
	h.Status = v1.HumanStatus{Phase: "Active", MatrixUserID: "@" + uid + ":example.test"}
	if err := f.svc.Client.Status().Update(f.t.Context(), h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *harness) loginRequest() *http.Request {
	f.t.Helper()
	result := f.call("GET", "/wecom/login", "", nil, 302).Result()
	u, err := result.Location()
	if err != nil || u.Query().Get("redirect_uri") != f.svc.Origin+callbackPath {
		f.t.Fatal("incorrect redirect origin")
	}
	req := httptest.NewRequest("GET", callbackPath+"?code=test-code&state="+u.Query().Get("state"), nil)
	req.AddCookie(result.Cookies()[0])
	return req
}
func (f *harness) ticket() string {
	f.t.Helper()
	result := f.do(f.loginRequest(), 303).Result()
	if result.Header.Get("Location") != "/dashboard/api/auth/wecom/" {
		f.t.Fatal("unexpected redirect")
	}
	for _, cookie := range result.Cookies() {
		if cookie.Name == ticketCookie && cookie.Secure && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode && cookie.Path == "/" && cookie.MaxAge == 60 && len(cookie.Value) == 43 {
			return cookie.Value
		}
	}
	f.t.Fatal("missing one-time ticket")
	return ""
}

func (f *harness) login() *http.Cookie {
	f.t.Helper()
	body := map[string]string{"ticket": f.ticket()}
	result := decode[struct {
		Token, Name, MatrixUserID string
		PermissionLevel           int
	}](f.t, f.call("POST", "/wecom/exchange", "", body, 200))
	if !strings.HasPrefix(result.Token, SessionPrefix) || result.Name == "" || result.MatrixUserID == "" || result.PermissionLevel == 0 {
		f.t.Fatal("incomplete session")
	}
	f.call("POST", "/wecom/exchange", "", body, 401)
	return &http.Cookie{Name: "test", Value: result.Token}
}

func TestDashboardTicketExpiration(t *testing.T) {
	f := setup(t)
	f.sync(departmentGrants())
	f.activate("alice")
	ticket := f.ticket()
	f.call("GET", "/me", ticket, nil, 401)
	if sessions := decode[[]session](t, f.call("GET", "/sessions", "admin", nil, 200)); len(sessions) != 0 {
		t.Fatal("ticket counted as a session")
	}
	f.now = f.now.Add(time.Minute)
	f.call("POST", "/wecom/exchange", "", map[string]string{"ticket": ticket}, 401)
}

func TestEnterpriseAdminBoundary(t *testing.T) {
	f := setup(t)
	for _, route := range []string{"/console/", "/console/app.js", "/console/style.css"} {
		f.call("GET", route, "", nil, 404)
	}
	for _, path := range []string{"/organization", "/resources", "/sessions", "/mcp"} {
		f.call("GET", path, "", nil, 401)
		for _, role := range []string{"human", "manager", "team-leader", "worker"} {
			f.call("GET", path, role, nil, 403)
		}
	}
	for _, path := range []string{"/organization/sync", "/organization/preview", "/endpoints/support"} {
		f.call("POST", path, "manager", map[string]any{}, 403)
	}
	f.call("PUT", "/mcp/files/design", "worker", map[string]any{}, 403)
	f.call("POST", "/organization/preview", "admin", map[string]any{"permissionLevel": 1}, 400)
	if r := f.call("GET", "/resources", "admin", nil, 200); strings.Contains(r.Body.String(), "other") {
		t.Fatal("worker leaked across controllers")
	}
}

func TestEnterpriseTokenNeverForwardedToMatrix(t *testing.T) {
	f := setup(t)
	f.sync(departmentGrants())
	h := f.activate("alice")
	cookie := f.login()
	api := decode[struct{ Token string }](t, f.call("POST", "/session/token", cookie.Value, nil, 200))
	exchanges := 0
	f.svc.MatrixToken = func(_ context.Context, actor *v1.Human) (string, error) {
		exchanges++
		if actor.Name != h.Name || actor.Status.MatrixUserID != h.Status.MatrixUserID {
			t.Fatal("wrong Matrix user")
		}
		return "matrix-user-token", nil
	}
	f.mux.Handle("GET /matrix-test", f.svc.ForMatrix(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer matrix-user-token" {
			t.Fatal("forwarded a Controller credential")
		}
		w.WriteHeader(204)
	})))
	call := func(raw string, status int) {
		req := httptest.NewRequest("GET", "/matrix-test", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		f.do(req, status)
		if req.Header.Get("Authorization") != "Bearer "+raw {
			t.Fatal("request credentials mutated")
		}
	}
	call("matrix-user-token", 204)
	call(api.Token, 204)
	call(keyPrefix+"invalid", 401)
	call(SessionPrefix+"unknown", 401)
	f.call("POST", "/logout", cookie.Value, nil, 204)
	call(api.Token, 401)
	if exchanges != 1 {
		t.Fatalf("unexpected token exchanges %d", exchanges)
	}
}

func TestEnterpriseEnvironmentIsOptIn(t *testing.T) {
	for _, k := range []string{"ENTERPRISE_ENABLED", "ENTERPRISE_ORIGIN", "ENTERPRISE_SESSION_TTL", "WECOM_SYNC_INTERVAL", "WECOM_CORP_ID", "WECOM_AGENT_ID", "WECOM_SECRET", "ENTERPRISE_TARGETS", "ENTERPRISE_MANAGED_AGENTS"} {
		t.Setenv("AGENTTEAMS_"+k, "")
	}
	if c, err := ConfigFromEnv(); c != nil || err != nil {
		t.Fatal("enterprise enabled by default")
	}
	t.Setenv("AGENTTEAMS_ENTERPRISE_ENABLED", "true")
	for _, bad := range []string{"http://unsafe", "https://site/path", "https://login@target", "https://host?q=x", ""} {
		t.Setenv("AGENTTEAMS_ENTERPRISE_ORIGIN", bad)
		if _, err := ConfigFromEnv(); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	t.Setenv("AGENTTEAMS_ENTERPRISE_ORIGIN", "https://portal.test")
	t.Setenv("AGENTTEAMS_WECOM_CORP_ID", "wwcorp")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("partial WeCom configuration accepted")
	}
	t.Setenv("AGENTTEAMS_WECOM_AGENT_ID", "100001")
	t.Setenv("AGENTTEAMS_WECOM_SECRET", "fake-credential")
	t.Setenv("AGENTTEAMS_WECOM_SYNC_INTERVAL", "1s")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("unbounded sync frequency")
	}
	t.Setenv("AGENTTEAMS_WECOM_SYNC_INTERVAL", "10m")
	t.Setenv("AGENTTEAMS_ENTERPRISE_TARGETS", `{"hr":{"kind":"mcp","url":"http://host","token":"do-not-leak"}}`)
	if _, err := ConfigFromEnv(); err == nil || strings.Contains(err.Error(), "do-not-leak") {
		t.Fatal("unsafe upstream configuration")
	}
	t.Setenv("AGENTTEAMS_ENTERPRISE_TARGETS", `{"hr":{"kind":"mcp","url":"https://host.example/mcp","token":"secret"}}`)
	if c, err := ConfigFromEnv(); err != nil || c.Directory == nil || len(c.Targets) != 1 || c.SessionTTL != 8*time.Hour {
		t.Fatalf("cannot load config %v", err)
	}
}
