package enterprise

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func init() {
	RegisterSyncProvider(feishuSyncProvider{})
}

// feishuSyncProvider reads the directory from a Feishu/Lark (飞书) custom app.
//
// Credentials (required): appId, appSecret.
// Options: apiBase (default https://open.feishu.cn), rootDepartmentId
// (default "0", the virtual root), timeoutSeconds (1-120, default 15).
//
// Departments are discovered by walking /contact/v3/departments from the
// root; users are fetched per department with /contact/v3/users.
type feishuSyncProvider struct{}

func (feishuSyncProvider) Kind() string     { return SyncKindIM }
func (feishuSyncProvider) Provider() string { return "feishu" }

func (feishuSyncProvider) Validate(cfg *SyncSource, creds map[string]string) error {
	if strings.TrimSpace(creds["appId"]) == "" {
		return fmt.Errorf("飞书同步源缺少凭据 appId")
	}
	if strings.TrimSpace(creds["appSecret"]) == "" {
		return fmt.Errorf("飞书同步源缺少凭据 appSecret")
	}
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		if _, err := strconv.Atoi(v); err != nil {
			return fmt.Errorf("rootDepartmentId 必须为整数（根部门传 0）")
		}
	}
	if _, err := imSyncAPIBase(cfg.Options, "https://open.feishu.cn"); err != nil {
		return err
	}
	return nil
}

func (p feishuSyncProvider) Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error) {
	base, err := imSyncAPIBase(cfg.Options, "https://open.feishu.cn")
	if err != nil {
		return nil, err
	}
	client, cancel, err := imSyncClient(cfg.Options)
	if err != nil {
		return nil, err
	}
	defer cancel()

	token, err := p.tenantToken(ctx, client, base, creds)
	if err != nil {
		return nil, err
	}

	root := "0"
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		root = v
	}
	type deptItem struct {
		ExternalID       string
		ParentExternalID string
		Name             string
		Order            int
	}
	depts := []deptItem{}
	// Walk the department tree breadth-first from the virtual root (0).
	queue := []string{root}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		children, err := p.listDepartments(ctx, client, base, token, parent)
		if err != nil {
			return nil, err
		}
		for _, d := range children {
			depts = append(depts, deptItem{
				ExternalID:       d.ID,
				ParentExternalID: d.ParentID,
				Name:             d.Name,
				Order:            d.Order,
			})
			queue = append(queue, d.ID)
		}
	}

	users := []SyncUser{}
	for _, d := range depts {
		list, err := p.listUsers(ctx, client, base, token, d.ExternalID)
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

type feishuDept struct {
	ID       string
	ParentID string
	Name     string
	Order    int
}

func (feishuSyncProvider) tenantToken(ctx context.Context, client *http.Client, base string, creds map[string]string) (string, error) {
	var out struct {
		Code              int    `json:"code"`
		Msg               string `json:"msg"`
		TenantAccessToken string `json:"tenant_access_token"`
	}
	body := map[string]string{
		"app_id":     strings.TrimSpace(creds["appId"]),
		"app_secret": strings.TrimSpace(creds["appSecret"]),
	}
	if err := imSyncJSON(ctx, client, http.MethodPost, base+"/open-apis/auth/v3/tenant_access_token/internal", body, &out); err != nil {
		return "", err
	}
	if out.Code != 0 {
		return "", fmt.Errorf("飞书获取 tenant_access_token 失败（code %d）：%s", out.Code, out.Msg)
	}
	if out.TenantAccessToken == "" {
		return "", fmt.Errorf("飞书获取 tenant_access_token 失败：响应缺少 tenant_access_token")
	}
	return out.TenantAccessToken, nil
}

func feishuPagedGet(ctx context.Context, client *http.Client, base, path, token string, params url.Values, items any) (bool, string, error) {
	u := base + path + "?" + params.Encode()
	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			HasMore  bool            `json:"has_more"`
			PageToken string          `json:"page_token"`
			Items    json.RawMessage `json:"items"`
		} `json:"data"`
	}
	if err := imSyncJSONAuth(ctx, client, u, token, &out); err != nil {
		return false, "", err
	}
	if out.Code != 0 {
		return false, "", fmt.Errorf("飞书读取数据失败（code %d）：%s", out.Code, out.Msg)
	}
	if len(out.Data.Items) > 0 {
		if err := json.Unmarshal(out.Data.Items, items); err != nil {
			return false, "", fmt.Errorf("飞书响应 items 解析失败：%w", err)
		}
	}
	return out.Data.HasMore, out.Data.PageToken, nil
}

func (feishuSyncProvider) listDepartments(ctx context.Context, client *http.Client, base, token, parentID string) ([]feishuDept, error) {
	depts := []feishuDept{}
	params := url.Values{"parent_department_id": {parentID}, "page_size": {"50"}}
	for page := 0; page < 100; page++ {
		var items []struct {
			DepartmentID      string `json:"department_id"`
			ParentDepartmentID string `json:"parent_department_id"`
			Name              string `json:"name"`
			Order             string `json:"order"`
		}
		hasMore, next, err := feishuPagedGet(ctx, client, base, "/open-apis/contact/v3/departments", token, params, &items)
		if err != nil {
			return nil, err
		}
		for _, d := range items {
			depts = append(depts, feishuDept{
				ID:       d.DepartmentID,
				ParentID: d.ParentDepartmentID,
				Name:     d.Name,
				Order:    scalarInt(d.Order),
			})
		}
		if !hasMore {
			return depts, nil
		}
		params.Set("page_token", next)
	}
	return nil, fmt.Errorf("飞书部门分页超过上限")
}

func (feishuSyncProvider) listUsers(ctx context.Context, client *http.Client, base, token, deptID string) ([]SyncUser, error) {
	users := []SyncUser{}
	params := url.Values{
		"department_id": {deptID},
		"page_size":     {"50"},
		"user_id_type":  {"user_id"},
	}
	for page := 0; page < 100; page++ {
		var items []struct {
			UserID        string `json:"user_id"`
			Name          string `json:"name"`
			Title         string `json:"title"`
			DepartmentIDs []string `json:"department_ids"`
			Status        struct {
				IsActivated bool `json:"is_activated"`
				IsFrozen    bool `json:"is_frozen"`
				IsResigned  bool `json:"is_resigned"`
			} `json:"status"`
		}
		hasMore, next, err := feishuPagedGet(ctx, client, base, "/open-apis/contact/v3/users", token, params, &items)
		if err != nil {
			return nil, err
		}
		for _, u := range items {
			main := ""
			if len(u.DepartmentIDs) > 0 {
				main = u.DepartmentIDs[0]
			}
			users = append(users, SyncUser{
				ExternalID:     u.UserID,
				Name:           u.Name,
				DepartmentIDs:  cleanIDList(u.DepartmentIDs),
				MainDepartment: main,
				Position:       u.Title,
				Active:         u.Status.IsActivated && !u.Status.IsFrozen && !u.Status.IsResigned,
			})
		}
		if !hasMore {
			return users, nil
		}
		params.Set("page_token", next)
	}
	return nil, fmt.Errorf("飞书部门 %s 用户分页超过上限", deptID)
}
