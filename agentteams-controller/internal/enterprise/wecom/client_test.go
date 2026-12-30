package wecom

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixture(t *testing.T, serve func(string, url.Values) string) *Client {
	t.Helper()
	c, err := New("wwcorp", "100003", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "qyapi.weixin.qq.com" || r.Method != "GET" {
			t.Fatalf("unexpected destination %s", r.URL.Host)
		}
		body := serve(strings.TrimPrefix(r.URL.Path, "/cgi-bin/"), r.URL.Query())
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return c
}

const appToken = `{"errcode":0,"access_token":"test-token","expires_in":7200}`
const multi = `{"userid":"Jo","name":"乔","department":[4,2],"main_department":2,"is_leader_in_dept":[1,0],"position":"开发","status":1}`

func TestDirectoryAndLoginShareOnlyPrimaryDepartment(t *testing.T) {
	calls := map[string]int{}
	c := fixture(t, func(path string, q url.Values) string {
		calls[path]++
		if path != "gettoken" && q.Get("access_token") != "test-token" {
			t.Fatal("missing app token")
		}
		switch path {
		case "gettoken":
			if q.Get("corpid") != "wwcorp" || q.Get("corpsecret") != "test-secret" {
				t.Fatal("wrong app")
			}
			return appToken
		case "department/list":
			return `{"errcode":0,"department":[{"id":1,"parentid":0,"name":"公司"},{"id":4,"parentid":2,"name":"子部"},{"id":2,"parentid":1,"name":"研发"}]}`
		case "user/list":
			if q.Get("fetch_child") != "0" {
				t.Fatal("must enumerate each department")
			}
			if q.Get("department_id") == "1" {
				return `{"errcode":0,"userlist":[{"userid":"AA","name":"安","department":[1],"status":1,"is_leader_in_dept":[1]}]}`
			}
			return `{"errcode":0,"userlist":[` + multi + `]}`
		case "auth/getuserinfo":
			if q.Get("code") != "temporary" {
				t.Fatal("missing code")
			}
			return `{"errcode":0,"UserId":"Jo"}`
		case "user/get":
			return `{"errcode":0,` + multi[1:]
		default:
			t.Fatalf("unexpected %s", path)
		}
		return ""
	})
	d, err := c.Directory(t.Context())
	if err != nil || len(d.Issues) != 0 || len(d.Departments) != 3 || len(d.Members) != 2 || !d.Members[0].Leader || d.Departments[2].ParentID != 2 {
		t.Fatalf("directory=%+v err=%v", d, err)
	}
	m, err := c.Authenticate(t.Context(), "temporary")
	if err != nil || m != d.Members[1] || m.UserID != "jo" || m.DepartmentID != 2 || m.Leader || !m.Active {
		t.Fatalf("wrong primary %+v %v", m, err)
	}
	if calls["user/list"] != 3 || calls["gettoken"] != 1 {
		t.Fatalf("calls=%v", calls)
	}
	for _, mobile := range []bool{false, true} {
		redirect := "https://console.example.test/api/callback"
		u, err := url.Parse(c.LoginURL(redirect, "xyz", mobile))
		if err != nil || u.Query().Get("redirect_uri") != redirect || u.Query().Get("state") != "xyz" || u.Query().Get("agentid") != "100003" || strings.Contains(u.String(), "test-secret") {
			t.Fatal("unsafe login URL")
		}
		if mobile && (u.Host != "open.weixin.qq.com" || u.Query().Get("scope") != "snsapi_base" || u.Fragment != "wechat_redirect") {
			t.Fatal("in-app OAuth URL")
		}
		if !mobile && (u.Host != "login.work.weixin.qq.com" || u.Query().Get("login_type") != "CorpApp") {
			t.Fatal("desktop login URL")
		}
	}
}

func TestDirectoryResolvesMissingMainOnlyOnce(t *testing.T) {
	for _, profile := range []string{multi, strings.Replace(multi, `"Jo"`, `"Another"`, 1), strings.Replace(multi, `"main_department":2`, `"main_department":0`, 1)} {
		reads := 0
		c := fixture(t, func(path string, q url.Values) string {
			switch path {
			case "gettoken":
				return appToken
			case "department/list":
				return `{"errcode":0,"department":[{"id":2,"name":"研发"},{"id":4,"parentid":2,"name":"子部"}]}`
			case "user/list":
				return `{"errcode":0,"userlist":[{"userid":"Jo","department":[4,2],"status":1}]}`
			case "user/get":
				reads++
				if q.Get("userid") != "Jo" {
					t.Fatal("queried another employee")
				}
				return `{"errcode":0,` + profile[1:]
			}
			t.Fatal("unexpected request")
			return ""
		})
		d, err := c.Directory(t.Context())
		if err != nil || reads != 1 {
			t.Fatalf("detail reads=%d err=%v", reads, err)
		}
		if profile == multi {
			if len(d.Issues) > 0 || len(d.Members) != 1 || d.Members[0].DepartmentID != 2 || d.Members[0].Leader {
				t.Fatalf("unexpected employee %+v", d)
			}
		} else if len(d.Members) != 0 || len(d.Issues) == 0 {
			t.Fatalf("ambiguous profile accepted %+v", d)
		}
	}
}

func TestRejectUnknownDepartmentAndInactiveUsers(t *testing.T) {
	for _, u := range []user{
		{ID: "a", Departments: []int64{1, 2}, Status: 1},
		{ID: "a", Departments: []int64{1}, Main: 2, Status: 1},
		{ID: "a", Departments: []int64{1}},
		{ID: "", Departments: []int64{1}, Status: 1},
	} {
		if _, err := u.member(); err == nil {
			t.Errorf("accepted %+v", u)
		}
	}
	for _, status := range []int{2, 4, 5} {
		member, err := (user{ID: "abc", Departments: []int64{2}, Status: status}).member()
		if err != nil || member.Active {
			t.Fatal("status accepted as active")
		}
	}
	for _, identity := range []string{`{"errcode":0,"OpenId":"external"}`, `{"errcode":0,"userid":"inactive"}`} {
		c := fixture(t, func(path string, q url.Values) string {
			switch path {
			case "gettoken":
				return appToken
			case "auth/getuserinfo":
				return identity
			}
			return `{"errcode":0,"userid":"inactive","department":[1],"status":2}`
		})
		if _, err := c.Authenticate(t.Context(), "code"); err == nil {
			t.Fatal("unverified login accepted")
		}
	}
}

func TestIncompleteDirectoryAndTokenErrors(t *testing.T) {
	root := Department{ID: 1, Name: "root"}
	for _, depts := range [][]Department{
		{}, {root, root}, {root, {ID: 4, Name: "other"}}, {root, {ID: 2, Name: "missing", ParentID: 3}},
		{root, {ID: 2, Name: "loop", ParentID: 3}, {ID: 3, Name: "loop", ParentID: 2}},
	} {
		if _, err := validateTree(depts); err == nil {
			t.Errorf("accepted incomplete tree: %+v", depts)
		}
	}
	tokens, reads := 0, 0
	c := fixture(t, func(path string, _ url.Values) string {
		if path == "gettoken" {
			tokens++
			return appToken
		}
		reads++
		return `{"errcode":42001,"errmsg":"expired test-secret"}`
	})
	if _, err := c.Directory(t.Context()); err == nil || strings.Contains(err.Error(), "test-secret") || tokens != 2 || reads != 2 {
		t.Fatalf("unbounded refresh or leaked detail %v %d %d", err, tokens, reads)
	}
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { return nil, errors.New("test-secret " + r.URL.String()) })
	if _, err := c.Authenticate(context.Background(), "private-code"); err == nil || strings.Contains(err.Error(), "private-code") || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("transport error leaked: %v", err)
	}
}

func TestBadPageNeverReturnsPartialSnapshot(t *testing.T) {
	for _, body := range []string{`{"errcode":60011}`, `{"errcode":0}`, `{}`, `not-json`} {
		c := fixture(t, func(path string, q url.Values) string {
			if path == "gettoken" {
				return appToken
			}
			if path == "department/list" {
				return `{"errcode":0,"department":[{"id":1,"name":"root"},{"id":2,"name":"sub","parentid":1}]}`
			}
			if q.Get("department_id") == "1" {
				return `{"errcode":0,"userlist":[{"userid":"ok","status":1,"department":[1]}]}`
			}
			return body
		})
		if d, err := c.Directory(t.Context()); err == nil || len(d.Members) > 0 {
			t.Errorf("incomplete snapshot used: %+v", d)
		}
	}
}
