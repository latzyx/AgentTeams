package wecom

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type Department struct {
	ID       int64  `json:"id"`
	ParentID int64  `json:"parentId"`
	Name     string `json:"name"`
	Order    int64  `json:"order"`
}

// A member has exactly one department. Secondary department memberships are
// consumed only to select the primary entry in WeCom's parallel leader array.
type Member struct {
	UserID       string `json:"userId"`
	Name         string `json:"name"`
	DepartmentID int64  `json:"departmentId"`
	Position     string `json:"position,omitempty"`
	Leader       bool   `json:"leader"`
	Active       bool   `json:"active"`
}

type Directory struct {
	Departments []Department `json:"departments"`
	Members     []Member     `json:"members"`
	Issues      []string     `json:"issues,omitempty"`
}

type user struct {
	ID          string  `json:"userid"`
	Name        string  `json:"name"`
	Departments []int64 `json:"department"`
	Main        int64   `json:"main_department"`
	Leaders     []int   `json:"is_leader_in_dept"`
	Position    string  `json:"position"`
	Status      int     `json:"status"`
}

func (u user) member() (Member, error) {
	uid := strings.ToLower(strings.TrimSpace(u.ID))
	if uid == "" || len(uid) > 128 || strings.ContainsAny(uid, "\x00\r\n") {
		return Member{}, errors.New("成员缺少有效的企业微信账号")
	}
	if u.Main == 0 && len(u.Departments) == 1 {
		u.Main = u.Departments[0]
	}
	idx := slices.Index(u.Departments, u.Main)
	if u.Main <= 0 || idx < 0 {
		return Member{}, fmt.Errorf("%s 的主部门无法确认，请在企业微信补全主部门", uid)
	}
	if u.Status != 1 && u.Status != 2 && u.Status != 4 && u.Status != 5 {
		return Member{}, fmt.Errorf("%s 的在职状态无法确认", uid)
	}
	name := strings.TrimSpace(u.Name)
	if name == "" {
		name = u.ID
	}
	return Member{UserID: uid, Name: name, DepartmentID: u.Main, Position: u.Position, Active: u.Status == 1,
		Leader: idx < len(u.Leaders) && u.Leaders[idx] == 1}, nil
}

// Validate the whole visible tree before requesting its members. A missing
// parent commonly means that application permissions have been narrowed.
func validateTree(all []Department) (map[int64]int64, error) {
	parents := make(map[int64]int64, len(all))
	roots := 0
	for _, d := range all {
		if _, dup := parents[d.ID]; dup || d.ID < 1 || d.ParentID < 0 || strings.TrimSpace(d.Name) == "" {
			return nil, errors.New("企业微信部门编号或名称无效")
		}
		if d.ParentID == 0 {
			roots++
		}
		parents[d.ID] = d.ParentID
	}
	if roots != 1 {
		return nil, errors.New("无法确认企业微信根部门，请检查应用通讯录可见范围")
	}
	seen := map[int64]bool{}
	for _, d := range all {
		path := []int64{}
		for id := d.ID; id != 0 && !seen[id]; {
			parent, ok := parents[id]
			if !ok || len(path) > 128 {
				return nil, errors.New("企业微信部门层级不完整或存在循环")
			}
			path = append(path, id)
			id = parent
		}
		for _, id := range path {
			seen[id] = true
		}
	}
	return parents, nil
}

func (c *Client) Directory(ctx context.Context) (Directory, error) {
	var result struct {
		Departments []Department `json:"department"`
	}
	if err := c.call(ctx, "department/list", url.Values{}, &result); err != nil {
		return Directory{}, err
	}
	all := result.Departments
	parents, err := validateTree(all)
	if err != nil {
		return Directory{}, err
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	out := Directory{Departments: all, Members: []Member{}}
	users := map[string]Member{}
	profiles := map[string]user{}
	issues := map[string]bool{}
	for _, d := range all {
		var page struct {
			Users []user `json:"userlist"`
		}
		// fetch_child is not reliable for custom apps. Read each department
		// directly and deduplicate by immutable company-scoped user ID.
		if err := c.call(ctx, "user/list", url.Values{"department_id": {strconv.FormatInt(d.ID, 10)}, "fetch_child": {"0"}}, &page); err != nil {
			return Directory{}, fmt.Errorf("部门 %d 同步失败，%w", d.ID, err)
		}
		if page.Users == nil {
			return Directory{}, fmt.Errorf("部门 %d 未返回成员列表", d.ID)
		}
		for _, u := range page.Users {
			// Some app scopes omit main_department in the department listing.
			// Read the authoritative profile once, regardless of how many times
			// this account appears. Never pick the first department by order.
			if u.Main == 0 && len(u.Departments) > 1 && u.ID != "" {
				id := strings.ToLower(u.ID)
				profile, found := profiles[id]
				if !found {
					if err := c.call(ctx, "user/get", url.Values{"userid": {u.ID}}, &profile); err != nil {
						return Directory{}, fmt.Errorf("成员 %s 的主部门查询失败，%w", id, err)
					}
					profiles[id] = profile
				}
				if !strings.EqualFold(profile.ID, u.ID) || profile.Status != u.Status ||
					!slices.Contains(u.Departments, d.ID) || !slices.Contains(u.Departments, profile.Main) {
					issues[id+" 的主部门无法确认或成员数据有变更，请重新预览"] = true
					continue
				}
				u = profile
			}
			person, err := u.member()
			if err != nil {
				issues[err.Error()] = true
				continue
			}
			if _, exists := parents[person.DepartmentID]; !exists || !slices.Contains(u.Departments, d.ID) {
				issues[person.UserID+" 的主部门不在应用可见范围或部门数据不一致"] = true
				continue
			}
			if prev, ok := users[person.UserID]; ok && person != prev {
				issues[person.UserID+" 在读取期间发生变更，请重新预览"] = true
				continue
			}
			users[person.UserID] = person
		}
	}
	for _, person := range users {
		out.Members = append(out.Members, person)
	}
	for problem := range issues {
		out.Issues = append(out.Issues, problem)
	}
	sort.Slice(out.Members, func(i, j int) bool { return out.Members[i].UserID < out.Members[j].UserID })
	sort.Strings(out.Issues)
	return out, nil
}
