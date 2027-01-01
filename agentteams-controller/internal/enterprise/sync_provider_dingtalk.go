package enterprise

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func init() {
	RegisterSyncProvider(dingtalkSyncProvider{})
}

// dingtalkSyncProvider reads the directory from a DingTalk (钉钉) self-built
// app.
//
// Credentials (required): appKey, appSecret.
// Options: apiBase (default https://oapi.dingtalk.com), rootDepartmentId
// (default 1), timeoutSeconds (1-120, default 15).
//
// Departments are discovered by walking /topapi/v2/department/listsub from the
// root; users are fetched per department with /topapi/v2/user/list.
type dingtalkSyncProvider struct{}

func (dingtalkSyncProvider) Kind() string     { return SyncKindIM }
func (dingtalkSyncProvider) Provider() string { return "dingtalk" }

func (dingtalkSyncProvider) Validate(cfg *SyncSource, creds map[string]string) error {
	if strings.TrimSpace(creds["appKey"]) == "" {
		return fmt.Errorf("钉钉同步源缺少凭据 appKey")
	}
	if strings.TrimSpace(creds["appSecret"]) == "" {
		return fmt.Errorf("钉钉同步源缺少凭据 appSecret")
	}
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n <= 0 {
			return fmt.Errorf("rootDepartmentId 必须为正整数")
		}
	}
	if _, err := imSyncAPIBase(cfg.Options, "https://oapi.dingtalk.com"); err != nil {
		return err
	}
	return nil
}

func (p dingtalkSyncProvider) Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error) {
	base, err := imSyncAPIBase(cfg.Options, "https://oapi.dingtalk.com")
	if err != nil {
		return nil, err
	}
	client, cancel, err := imSyncClient(cfg.Options)
	if err != nil {
		return nil, err
	}
	defer cancel()

	token, err := p.token(ctx, client, base, creds)
	if err != nil {
		return nil, err
	}

	root := 1
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			root = n
		}
	}
	type deptItem struct {
		ExternalID       string
		ParentExternalID string
		Name             string
		Order            int
	}
	depts := []deptItem{}
	// Walk the department tree breadth-first from the root department.
	queue := []int{root}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		children, err := p.listDepartments(ctx, client, base, token, parent)
		if err != nil {
			return nil, err
		}
		for _, d := range children {
			depts = append(depts, deptItem{
				ExternalID:       strconv.Itoa(d.ID),
				ParentExternalID: strconv.Itoa(d.ParentID),
				Name:             d.Name,
			})
			queue = append(queue, d.ID)
		}
	}

	users := []SyncUser{}
	for _, d := range depts {
		deptID, _ := strconv.Atoi(d.ExternalID)
		list, err := p.listUsers(ctx, client, base, token, deptID)
		if err != nil {
			return nil, err
		}
		users = append(users, list...)
	}

	out := &SyncDirectory{
		Departments: make([]SyncDepartment, 0, len(depts)),
		Users:       users,
	}
	for _, d := range depts {
		out.Departments = append(out.Departments, SyncDepartment{
			ExternalID:       d.ExternalID,
			ParentExternalID: d.ParentExternalID,
			Name:             d.Name,
			Order:            d.Order,
		})
	}
	return out, nil
}

type dingtalkDept struct {
	ID       int    `json:"dept_id"`
	ParentID int    `json:"parent_id"`
	Name     string `json:"name"`
}

func (dingtalkSyncProvider) token(ctx context.Context, client *http.Client, base string, creds map[string]string) (string, error) {
	u := base + "/gettoken?appkey=" + url.QueryEscape(strings.TrimSpace(creds["appKey"])) +
		"&appsecret=" + url.QueryEscape(strings.TrimSpace(creds["appSecret"]))
	var out struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
	}
	if err := imSyncJSON(ctx, client, http.MethodGet, u, nil, &out); err != nil {
		return "", err
	}
	if out.ErrCode != 0 {
		return "", fmt.Errorf("钉钉获取 access_token 失败（errcode %d）：%s", out.ErrCode, out.ErrMsg)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("钉钉获取 access_token 失败：响应缺少 access_token")
	}
	return out.AccessToken, nil
}

func (dingtalkSyncProvider) listDepartments(ctx context.Context, client *http.Client, base, token string, parentID int) ([]dingtalkDept, error) {
	const api = "/topapi/v2/department/listsub?access_token="
	out := struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Result  []dingtalkDept `json:"result"`
	}{}
	if err := imSyncJSON(ctx, client, http.MethodPost, base+api+url.QueryEscape(token), map[string]int{"dept_id": parentID}, &out); err != nil {
		return nil, err
	}
	if out.ErrCode != 0 {
		return nil, fmt.Errorf("钉钉读取部门失败（errcode %d）：%s", out.ErrCode, out.ErrMsg)
	}
	return out.Result, nil
}

func (dingtalkSyncProvider) listUsers(ctx context.Context, client *http.Client, base, token string, deptID int) ([]SyncUser, error) {
	users := []SyncUser{}
	cursor := 0
	for page := 0; page < 100; page++ {
		out := struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
			Result  struct {
				HasMore    bool `json:"has_more"`
				NextCursor int  `json:"next_cursor"`
				List       []struct {
					UserID     string   `json:"userid"`
					Name       string   `json:"name"`
					Title      string   `json:"title"`
					Active     bool     `json:"active"`
					DeptIDList []int    `json:"dept_id_list"`
				} `json:"list"`
			} `json:"result"`
		}{}
		body := map[string]any{"dept_id": deptID, "cursor": cursor, "size": 100}
		if err := imSyncJSON(ctx, client, http.MethodPost, base+"/topapi/v2/user/list?access_token="+url.QueryEscape(token), body, &out); err != nil {
			return nil, err
		}
		if out.ErrCode != 0 {
			return nil, fmt.Errorf("钉钉读取部门 %d 用户失败（errcode %d）：%s", deptID, out.ErrCode, out.ErrMsg)
		}
		for _, u := range out.Result.List {
			main := ""
			if len(u.DeptIDList) > 0 {
				main = strconv.Itoa(u.DeptIDList[0])
			}
			deptIDs := make([]string, 0, len(u.DeptIDList))
			for _, id := range u.DeptIDList {
				deptIDs = append(deptIDs, strconv.Itoa(id))
			}
			users = append(users, SyncUser{
				ExternalID:     u.UserID,
				Name:           u.Name,
				DepartmentIDs:  deptIDs,
				MainDepartment: main,
				Position:       u.Title,
				Active:         u.Active,
			})
		}
		if !out.Result.HasMore {
			return users, nil
		}
		cursor = out.Result.NextCursor
	}
	return users, fmt.Errorf("钉钉部门 %d 用户分页超过上限", deptID)
}

// ---------- shared IM HTTP helpers ----------

func imSyncAPIBase(options map[string]string, def string) (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(options["apiBase"]), "/")
	if raw == "" {
		raw = def
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("apiBase 无效：%s", raw)
	}
	return raw, nil
}

func imSyncClient(options map[string]string) (*http.Client, context.CancelFunc, error) {
	timeout := 15 * time.Second
	if raw := strings.TrimSpace(options["timeoutSeconds"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > 120 {
			return nil, nil, fmt.Errorf("options.timeoutSeconds 必须为 1-120 的整数")
		}
		timeout = time.Duration(n) * time.Second
	}
	return &http.Client{Timeout: timeout}, func() {}, nil
}

func imSyncJSON(ctx context.Context, client *http.Client, method, u string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d：%s", res.StatusCode, truncateForLog(raw))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("响应解析失败：%w", err)
	}
	return nil
}

func truncateForLog(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// imSyncJSONAuth issues an authenticated GET/POST JSON request with a Bearer
// token (Feishu open API style) and decodes the response.
func imSyncJSONAuth(ctx context.Context, client *http.Client, u, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d：%s", res.StatusCode, truncateForLog(raw))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("响应解析失败：%w", err)
	}
	return nil
}
