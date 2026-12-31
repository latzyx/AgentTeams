package enterprise

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Identity is one user returned by the enterprise IdP / directory.
type Identity struct {
	UserID         string
	Name           string
	DepartmentIDs  []int
	MainDepartment int
	Position       string
	Leader         bool
	Active         bool
}

// Directory abstracts the enterprise identity provider and org directory.
// Implementations: MockDirectory (local mock) and WeComDirectory (real WeCom).
type Directory interface {
	// AuthorizeURL returns the browser URL to start SSO login.
	AuthorizeURL(state, redirectURI string) string
	// ResolveCode exchanges an authorization code for the logged-in identity.
	ResolveCode(ctx context.Context, code string) (*Identity, error)
	// Departments returns the enterprise department tree.
	Departments(ctx context.Context) ([]Department, error)
	// Users returns directory users with department assignments.
	Users(ctx context.Context) ([]Identity, error)
}

// NewDirectory builds the configured directory adapter. With no WeCom
// credentials it returns the local mock only when WeCom is enabled in mock
// mode; otherwise nil (WeCom disabled).
func NewDirectory(cfg Config) Directory {
	if !cfg.WeComEnabled {
		return nil
	}
	if cfg.WeComMock {
		// The mock directory is only honoured in explicit mock mode; a
		// production deployment must never fall back to it.
		if !cfg.MockMode {
			return nil
		}
		return NewMockDirectory()
	}
	if cfg.WeComCorpID == "" || cfg.WeComSecret == "" {
		return nil
	}
	return NewWeComDirectory(cfg)
}

// MockDirectory is a self-contained local IdP/directory for development and
// tests. It mirrors the shape of a real enterprise WeCom directory.
type MockDirectory struct {
	departments []Department
	users       []Identity
}

func NewMockDirectory() *MockDirectory {
	return &MockDirectory{
		departments: []Department{
			{ID: 1, ParentID: 0, Name: "总部", Order: 1},
			{ID: 2, ParentID: 1, Name: "产品与研发", Order: 2},
			{ID: 3, ParentID: 1, Name: "运营", Order: 1},
		},
		users: []Identity{
			{UserID: "wecom-admin", Name: "系统管理员", DepartmentIDs: []int{1}, MainDepartment: 1, Position: "管理员", Leader: true, Active: true},
			{UserID: "lin", Name: "林晓", DepartmentIDs: []int{2}, MainDepartment: 2, Position: "工程师", Active: true},
			{UserID: "chen", Name: "陈默", DepartmentIDs: []int{3}, MainDepartment: 3, Position: "运营专员", Active: true},
		},
	}
}

func (m *MockDirectory) AuthorizeURL(state, redirectURI string) string {
	return "/api/v1/enterprise/wecom/mock/authorize?state=" + url.QueryEscape(state)
}

func (m *MockDirectory) ResolveCode(_ context.Context, code string) (*Identity, error) {
	userID := strings.TrimPrefix(code, "mock:")
	if userID == "" {
		// Default to a non-administrator mock user so an unauthenticated
		// mock authorize click never grants administrator access.
		userID = m.users[0].UserID
		for _, u := range m.users {
			if u.UserID != "wecom-admin" {
				userID = u.UserID
				break
			}
		}
	}
	for i := range m.users {
		if m.users[i].UserID == userID {
			cp := m.users[i]
			cp.DepartmentIDs = append([]int(nil), m.users[i].DepartmentIDs...)
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("unknown mock user %q", userID)
}

func (m *MockDirectory) Departments(_ context.Context) ([]Department, error) {
	out := append([]Department(nil), m.departments...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MockDirectory) Users(_ context.Context) ([]Identity, error) {
	out := make([]Identity, len(m.users))
	copy(out, m.users)
	return out, nil
}

// WeComDirectory talks to the WeCom (企业微信) API. Credentials are configured
// through environment variables; tests use the mock implementation.
type WeComDirectory struct {
	cfg  Config
	http *http.Client

	mu          sync.Mutex
	refreshMu   sync.Mutex
	accessToken string
	expiresAt   time.Time
}

func NewWeComDirectory(cfg Config) *WeComDirectory {
	return &WeComDirectory{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}
}

// oauthBase returns the configurable OAuth authorize base URL.
func (d *WeComDirectory) oauthBase() string {
	return firstNonEmpty(strings.TrimRight(d.cfg.WeComOAuthBase, "/"), "https://open.weixin.qq.com")
}

// rootDepartment returns the configured directory root department id.
func (d *WeComDirectory) rootDepartment() int {
	if d.cfg.WeComRootDept > 0 {
		return d.cfg.WeComRootDept
	}
	return 1
}

func (d *WeComDirectory) AuthorizeURL(state, redirectURI string) string {
	q := url.Values{}
	q.Set("appid", d.cfg.WeComCorpID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", "snsapi_base")
	q.Set("state", state)
	return d.oauthBase() + "/connect/oauth2/authorize?" + q.Encode() + "#wechat_redirect"
}

type wecomEnvelope struct {
	ErrCode int    `json:"errcode"`
	ErrMsg  string `json:"errmsg"`
}

func (d *WeComDirectory) token(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.accessToken != "" && time.Now().Before(d.expiresAt) {
		token := d.accessToken
		d.mu.Unlock()
		return token, nil
	}
	d.mu.Unlock()

	// Serialize refreshes without holding d.mu across the HTTP call so
	// concurrent callers do not block on each other's network wait; a
	// caller that waited re-checks the refreshed token first.
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	d.mu.Lock()
	if d.accessToken != "" && time.Now().Before(d.expiresAt) {
		token := d.accessToken
		d.mu.Unlock()
		return token, nil
	}
	d.mu.Unlock()

	q := url.Values{}
	q.Set("corpid", d.cfg.WeComCorpID)
	q.Set("corpsecret", d.cfg.WeComSecret)
	raw, err := d.get(ctx, "/cgi-bin/gettoken?"+q.Encode())
	if err != nil {
		return "", err
	}
	var out struct {
		wecomEnvelope
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("wecom token response: %w", err)
	}
	if out.ErrCode != 0 || out.AccessToken == "" {
		return "", fmt.Errorf("wecom token error %d: %s", out.ErrCode, out.ErrMsg)
	}
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	d.mu.Lock()
	d.accessToken = out.AccessToken
	d.expiresAt = time.Now().Add(ttl - time.Minute)
	d.mu.Unlock()
	return out.AccessToken, nil
}

func (d *WeComDirectory) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(d.cfg.WeComAPIBase, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wecom api status %d", resp.StatusCode)
	}
	return data, nil
}

func (d *WeComDirectory) ResolveCode(ctx context.Context, code string) (*Identity, error) {
	token, err := d.token(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("access_token", token)
	q.Set("code", code)
	raw, err := d.get(ctx, "/cgi-bin/auth/getuserinfo?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var who struct {
		wecomEnvelope
		UserId string `json:"userid"`
	}
	if err := json.Unmarshal(raw, &who); err != nil {
		return nil, err
	}
	if who.ErrCode != 0 || who.UserId == "" {
		return nil, fmt.Errorf("wecom getuserinfo error %d: %s", who.ErrCode, who.ErrMsg)
	}
	users, err := d.Users(ctx)
	if err != nil {
		return nil, err
	}
	for i := range users {
		if users[i].UserID == who.UserId {
			return &users[i], nil
		}
	}
	// User exists in WeCom but was not returned by the directory listing
	// (for example outside the visible department scope).
	q = url.Values{}
	q.Set("access_token", token)
	q.Set("userid", who.UserId)
	raw, err = d.get(ctx, "/cgi-bin/user/get?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var detail wecomUser
	if err := json.Unmarshal(raw, &detail); err != nil {
		return nil, err
	}
	if detail.ErrCode != 0 || detail.UserId == "" {
		return nil, fmt.Errorf("wecom user/get error %d: %s", detail.ErrCode, detail.ErrMsg)
	}
	id := detail.identity()
	return &id, nil
}

type wecomUser struct {
	wecomEnvelope
	UserId     string `json:"userid"`
	Name       string `json:"name"`
	Department []int  `json:"department"`
	MainDept   int    `json:"main_department"`
	Position   string `json:"position"`
	IsLeader   int    `json:"isleader"`
	Status     int    `json:"status"`
}

func (u wecomUser) identity() Identity {
	main := u.MainDept
	if main == 0 && len(u.Department) > 0 {
		main = u.Department[0]
	}
	return Identity{
		UserID:         u.UserId,
		Name:           u.Name,
		DepartmentIDs:  append([]int(nil), u.Department...),
		MainDepartment: main,
		Position:       u.Position,
		Leader:         u.IsLeader == 1,
		Active:         u.Status != 5,
	}
}

func (d *WeComDirectory) Departments(ctx context.Context) ([]Department, error) {
	token, err := d.token(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := d.get(ctx, "/cgi-bin/department/list?access_token="+url.QueryEscape(token))
	if err != nil {
		return nil, err
	}
	var out struct {
		wecomEnvelope
		Department []struct {
			ID       int    `json:"id"`
			Name     string `json:"name"`
			ParentID int    `json:"parentid"`
			Order    int    `json:"order"`
		} `json:"department"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.ErrCode != 0 {
		return nil, fmt.Errorf("wecom department/list error %d: %s", out.ErrCode, out.ErrMsg)
	}
	deps := make([]Department, 0, len(out.Department))
	for _, dep := range out.Department {
		deps = append(deps, Department{ID: dep.ID, ParentID: dep.ParentID, Name: dep.Name, Order: dep.Order})
	}
	sort.Slice(deps, func(i, j int) bool { return deps[i].ID < deps[j].ID })
	return deps, nil
}

func (d *WeComDirectory) Users(ctx context.Context) ([]Identity, error) {
	token, err := d.token(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("access_token", token)
	q.Set("department_id", strconv.Itoa(d.rootDepartment()))
	q.Set("fetch_child", "1")
	raw, err := d.get(ctx, "/cgi-bin/user/list?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var out struct {
		wecomEnvelope
		UserList []wecomUser `json:"userlist"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.ErrCode != 0 {
		return nil, fmt.Errorf("wecom user/list error %d: %s", out.ErrCode, out.ErrMsg)
	}
	users := make([]Identity, 0, len(out.UserList))
	for _, u := range out.UserList {
		users = append(users, u.identity())
	}
	sort.Slice(users, func(i, j int) bool { return users[i].UserID < users[j].UserID })
	return users, nil
}
