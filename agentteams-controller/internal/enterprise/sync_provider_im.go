package enterprise

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

func init() {
	RegisterSyncProvider(wecomSyncProvider{})
	RegisterSyncProvider(mockIMSyncProvider{})
}

// wecomSyncProvider adapts the existing WeCom directory client for
// configurable multi-source sync. Credentials: corpId, corpSecret. Options:
// apiBase (default https://qyapi.weixin.qq.com), rootDepartmentId (default 1).
type wecomSyncProvider struct{}

func (wecomSyncProvider) Kind() string     { return SyncKindIM }
func (wecomSyncProvider) Provider() string { return "wecom" }

func (wecomSyncProvider) Validate(cfg *SyncSource, creds map[string]string) error {
	if strings.TrimSpace(creds["corpId"]) == "" {
		return fmt.Errorf("企业微信同步源缺少凭据 corpId")
	}
	if strings.TrimSpace(creds["corpSecret"]) == "" {
		return fmt.Errorf("企业微信同步源缺少凭据 corpSecret")
	}
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n <= 0 {
			return fmt.Errorf("rootDepartmentId 必须为正整数")
		}
	}
	return nil
}

func (wecomSyncProvider) Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error) {
	root := 1
	if v := strings.TrimSpace(cfg.Options["rootDepartmentId"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			root = n
		}
	}
	wcfg := Config{
		WeComEnabled:  true,
		WeComCorpID:   strings.TrimSpace(creds["corpId"]),
		WeComSecret:   strings.TrimSpace(creds["corpSecret"]),
		WeComAPIBase:  firstNonEmpty(strings.TrimRight(strings.TrimSpace(cfg.Options["apiBase"]), "/"), "https://qyapi.weixin.qq.com"),
		WeComRootDept: root,
	}
	client := NewWeComDirectory(wcfg)
	departments, err := client.Departments(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取企业微信部门失败：%w", err)
	}
	users, err := client.Users(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取企业微信通讯录失败：%w", err)
	}
	out := &SyncDirectory{
		Departments: make([]SyncDepartment, 0, len(departments)),
		Users:       make([]SyncUser, 0, len(users)),
	}
	for _, d := range departments {
		parent := ""
		if d.ParentID != 0 {
			parent = strconv.Itoa(d.ParentID)
		}
		out.Departments = append(out.Departments, SyncDepartment{
			ExternalID:       strconv.Itoa(d.ID),
			ParentExternalID: parent,
			Name:             d.Name,
			Order:            d.Order,
		})
	}
	for _, u := range users {
		deptIDs := make([]string, 0, len(u.DepartmentIDs))
		for _, id := range u.DepartmentIDs {
			deptIDs = append(deptIDs, strconv.Itoa(id))
		}
		main := ""
		if u.MainDepartment != 0 {
			main = strconv.Itoa(u.MainDepartment)
		}
		out.Users = append(out.Users, SyncUser{
			ExternalID:     u.UserID,
			Name:           u.Name,
			DepartmentIDs:  deptIDs,
			MainDepartment: main,
			Position:       u.Position,
			Leader:         u.Leader,
			Active:         u.Active,
		})
	}
	return out, nil
}

// mockIMSyncProvider exposes the built-in mock directory as a configurable IM
// source for local development and tests. It is only accepted when the
// enterprise service runs in explicit mock mode.
type mockIMSyncProvider struct{}

func (mockIMSyncProvider) Kind() string     { return SyncKindIM }
func (mockIMSyncProvider) Provider() string { return "mock" }

func (mockIMSyncProvider) Validate(_ *SyncSource, _ map[string]string) error { return nil }

func (mockIMSyncProvider) Fetch(ctx context.Context, _ *SyncSource, _ map[string]string) (*SyncDirectory, error) {
	mock := NewMockDirectory()
	departments, err := mock.Departments(ctx)
	if err != nil {
		return nil, err
	}
	users, err := mock.Users(ctx)
	if err != nil {
		return nil, err
	}
	out := &SyncDirectory{
		Departments: make([]SyncDepartment, 0, len(departments)),
		Users:       make([]SyncUser, 0, len(users)),
	}
	for _, d := range departments {
		parent := ""
		if d.ParentID != 0 {
			parent = strconv.Itoa(d.ParentID)
		}
		out.Departments = append(out.Departments, SyncDepartment{
			ExternalID:       strconv.Itoa(d.ID),
			ParentExternalID: parent,
			Name:             d.Name,
			Order:            d.Order,
		})
	}
	for _, u := range users {
		deptIDs := make([]string, 0, len(u.DepartmentIDs))
		for _, id := range u.DepartmentIDs {
			deptIDs = append(deptIDs, strconv.Itoa(id))
		}
		main := ""
		if u.MainDepartment != 0 {
			main = strconv.Itoa(u.MainDepartment)
		}
		out.Users = append(out.Users, SyncUser{
			ExternalID:     u.UserID,
			Name:           u.Name,
			DepartmentIDs:  deptIDs,
			MainDepartment: main,
			Position:       u.Position,
			Leader:         u.Leader,
			Active:         u.Active,
		})
	}
	return out, nil
}
