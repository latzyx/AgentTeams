package enterprise

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// SyncProvider is the extension contract for configurable directory sources.
// Built-in providers live in this package (IM: wecom/mock, database:
// postgres/mysql, api: http); additional IM or data platforms can register
// themselves with RegisterSyncProvider from an init function or at startup
// without changing the sync service or its HTTP API.
//
// Implementations must be safe for concurrent use. Validate reports
// configuration errors (surfaced by the API as 400); Fetch reads the external
// directory and may return transport errors (surfaced as 502 by a run).
type SyncProvider interface {
	Kind() string
	Provider() string
	Validate(cfg *SyncSource, creds map[string]string) error
	Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error)
}

var (
	syncProviderMu sync.RWMutex
	syncProviders  = map[string]SyncProvider{}
)

// RegisterSyncProvider registers a provider under kind/provider. Registering
// the same key again replaces the previous provider.
func RegisterSyncProvider(p SyncProvider) {
	if p == nil {
		return
	}
	key := syncProviderKey(p.Kind(), p.Provider())
	if key == "/" {
		return
	}
	syncProviderMu.Lock()
	syncProviders[key] = p
	syncProviderMu.Unlock()
}

func syncProviderKey(kind, provider string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + "/" + strings.ToLower(strings.TrimSpace(provider))
}

func lookupSyncProvider(kind, provider string) (SyncProvider, bool) {
	syncProviderMu.RLock()
	p, ok := syncProviders[syncProviderKey(kind, provider)]
	syncProviderMu.RUnlock()
	return p, ok
}

// ---------- Field mapping helpers ----------

// maybeLookup resolves one logical field using the configured mapping path or
// the supplied default candidate names. Paths support dot-separated nested
// JSON objects; lookup falls back to case-insensitive key matching.
func maybeLookup(row map[string]any, configured string, defaults ...string) (any, bool) {
	if strings.TrimSpace(configured) != "" {
		return lookupPath(row, strings.TrimSpace(configured))
	}
	for _, name := range defaults {
		if v, ok := lookupPath(row, name); ok {
			return v, true
		}
	}
	return nil, false
}

func lookupPath(row map[string]any, path string) (any, bool) {
	if row == nil {
		return nil, false
	}
	parts := strings.Split(path, ".")
	var cur any = row
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := lookupMapKey(m, part)
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func lookupMapKey(m map[string]any, key string) (any, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case []byte:
		return strings.TrimSpace(string(t))
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func scalarInt(v any) int {
	s := scalarString(v)
	if s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int(f)
	}
	return 0
}

// scalarBool parses common boolean encodings. The second result reports
// whether the value was present and non-empty.
func scalarBool(v any) (bool, bool) {
	if v == nil {
		return false, false
	}
	if b, ok := v.(bool); ok {
		return b, true
	}
	s := strings.ToLower(strings.TrimSpace(scalarString(v)))
	if s == "" {
		return false, false
	}
	switch s {
	case "1", "true", "yes", "y", "on", "active", "enabled", "正常", "在职":
		return true, true
	case "0", "false", "no", "n", "off", "inactive", "disabled", "suspended", "terminated", "离职", "停用":
		return false, true
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n != 0, true
	}
	return true, true
}

func scalarStringList(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case []string:
		return cleanIDList(t)
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s := scalarString(item); s != "" {
				out = append(out, s)
			}
		}
		return cleanIDList(out)
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		if strings.HasPrefix(s, "[") {
			var arr []any
			if err := json.Unmarshal([]byte(s), &arr); err == nil {
				return scalarStringList(arr)
			}
		}
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
			// PostgreSQL text array literal: {a,b}
			s = strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
		}
		fields := strings.FieldsFunc(s, func(r rune) bool {
			return r == ',' || r == ';' || r == '|'
		})
		return cleanIDList(fields)
	default:
		if s := scalarString(v); s != "" {
			return []string{s}
		}
		return nil
	}
}

func cleanIDList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

// rowsToDirectory converts generic department and user records into the
// normalized directory shape using the configured field mapping.
func rowsToDirectory(deptRows, userRows []map[string]any, mapping SyncMapping) (*SyncDirectory, error) {
	out := &SyncDirectory{
		Departments: make([]SyncDepartment, 0, len(deptRows)),
		Users:       make([]SyncUser, 0, len(userRows)),
	}
	for i, row := range deptRows {
		v, _ := maybeLookup(row, mapping.DepartmentID, "id", "departmentId", "department_id")
		id := scalarString(v)
		if id == "" {
			return nil, fmt.Errorf("部门第 %d 行缺少部门 ID", i+1)
		}
		parentVal, _ := maybeLookup(row, mapping.DepartmentParentID, "parentId", "parent_id")
		nameVal, _ := maybeLookup(row, mapping.DepartmentName, "name", "departmentName", "department_name")
		orderVal, _ := maybeLookup(row, mapping.DepartmentOrder, "order", "sortOrder", "sort_order")
		name := scalarString(nameVal)
		if name == "" {
			name = id
		}
		out.Departments = append(out.Departments, SyncDepartment{
			ExternalID:       id,
			ParentExternalID: scalarString(parentVal),
			Name:             name,
			Order:            scalarInt(orderVal),
		})
	}
	for i, row := range userRows {
		v, _ := maybeLookup(row, mapping.UserID, "userId", "user_id", "id")
		id := scalarString(v)
		if id == "" {
			return nil, fmt.Errorf("用户第 %d 行缺少用户 ID", i+1)
		}
		nameVal, _ := maybeLookup(row, mapping.UserName, "name", "userName", "user_name")
		name := scalarString(nameVal)
		if name == "" {
			name = id
		}
		deptsVal, _ := maybeLookup(row, mapping.UserDepartments, "departmentIds", "department_ids", "departments", "department")
		mainVal, _ := maybeLookup(row, mapping.UserMainDepartment, "mainDepartmentId", "main_department_id", "mainDepartment", "main_department", "departmentId", "department_id")
		posVal, _ := maybeLookup(row, mapping.UserPosition, "position", "title")
		leaderVal, _ := maybeLookup(row, mapping.UserLeader, "leader", "isLeader", "is_leader")
		activeVal, activeSet := maybeLookup(row, mapping.UserActive, "active", "enabled", "isActive", "is_active", "status")

		deptIDs := scalarStringList(deptsVal)
		main := scalarString(mainVal)
		if main == "" {
			if _, ok := lookupPath(row, "mainDepartmentId"); !ok && strings.TrimSpace(mapping.UserMainDepartment) == "" {
				// UserDepartments may hold the primary department as a single value.
				if len(deptIDs) == 1 {
					main = deptIDs[0]
				}
			}
		}
		active := true
		if activeSet {
			if b, ok := scalarBool(activeVal); ok {
				active = b
			}
		}
		leader, _ := scalarBool(leaderVal)
		out.Users = append(out.Users, SyncUser{
			ExternalID:     id,
			Name:           name,
			DepartmentIDs:  deptIDs,
			MainDepartment: main,
			Position:       scalarString(posVal),
			Leader:         leader,
			Active:         active,
		})
	}
	return out, nil
}

// normalizeSyncDirectory validates provider output, applies the configured
// scope and returns a deterministic, filtered directory.
func normalizeSyncDirectory(dir *SyncDirectory, source *SyncSource) (*SyncDirectory, error) {
	if dir == nil {
		dir = &SyncDirectory{}
	}
	deptByID := map[string]*SyncDepartment{}
	depts := make([]SyncDepartment, 0, len(dir.Departments))
	for _, d := range dir.Departments {
		id := strings.TrimSpace(d.ExternalID)
		if id == "" {
			return nil, fmt.Errorf("部门缺少外部 ID")
		}
		if _, dup := deptByID[id]; dup {
			return nil, fmt.Errorf("部门 ID 重复：%s", id)
		}
		name := strings.TrimSpace(d.Name)
		if name == "" {
			name = id
		}
		parent := strings.TrimSpace(d.ParentExternalID)
		if parent == "0" || parent == id {
			parent = ""
		}
		cp := SyncDepartment{ExternalID: id, ParentExternalID: parent, Name: name, Order: d.Order}
		deptByID[id] = &cp
		depts = append(depts, cp)
	}
	for i := range depts {
		if p := depts[i].ParentExternalID; p != "" {
			if _, ok := deptByID[p]; !ok {
				depts[i].ParentExternalID = ""
			}
		}
	}

	scoped := cleanIDList(source.Scope.DepartmentIDs)
	if len(scoped) > 0 {
		include := map[string]bool{}
		for _, id := range scoped {
			if _, ok := deptByID[id]; !ok {
				return nil, fmt.Errorf("同步范围部门不存在：%s", id)
			}
			include[id] = true
		}
		for changed := true; changed; {
			changed = false
			for id, d := range deptByID {
				if include[id] {
					continue
				}
				if d.ParentExternalID != "" && include[d.ParentExternalID] {
					include[id] = true
					changed = true
				}
			}
		}
		filtered := make([]SyncDepartment, 0, len(depts))
		for _, d := range depts {
			if !include[d.ExternalID] {
				continue
			}
			if d.ParentExternalID != "" && !include[d.ParentExternalID] {
				d.ParentExternalID = ""
			}
			filtered = append(filtered, d)
		}
		depts = filtered
	}

	included := make(map[string]bool, len(depts))
	for _, d := range depts {
		included[d.ExternalID] = true
	}
	users := make([]SyncUser, 0, len(dir.Users))
	seenUsers := map[string]bool{}
	for _, u := range dir.Users {
		id := strings.TrimSpace(u.ExternalID)
		if id == "" {
			return nil, fmt.Errorf("用户缺少外部 ID")
		}
		if seenUsers[id] {
			return nil, fmt.Errorf("用户 ID 重复：%s", id)
		}
		seenUsers[id] = true

		deptIDs := make([]string, 0, len(u.DepartmentIDs))
		seenDept := map[string]bool{}
		for _, d := range u.DepartmentIDs {
			d = strings.TrimSpace(d)
			if d == "" || seenDept[d] || !included[d] {
				continue
			}
			seenDept[d] = true
			deptIDs = append(deptIDs, d)
		}
		main := strings.TrimSpace(u.MainDepartment)
		if main != "" && !included[main] {
			main = ""
		}
		if main == "" && len(deptIDs) > 0 {
			main = deptIDs[0]
		}
		if main != "" && !seenDept[main] {
			deptIDs = append([]string{main}, deptIDs...)
			seenDept[main] = true
		}
		if len(deptIDs) == 0 && len(scoped) > 0 {
			// The user is outside the scoped departments.
			continue
		}
		active := u.Active
		if main == "" {
			active = false
		}
		if !source.Scope.IncludeDisabled && !active && main != "" {
			// Disabled users are treated as absent; existing members become
			// suspended through the missing diff.
			continue
		}
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = id
		}
		users = append(users, SyncUser{
			ExternalID:     id,
			Name:           name,
			DepartmentIDs:  deptIDs,
			MainDepartment: main,
			Position:       strings.TrimSpace(u.Position),
			Leader:         u.Leader,
			Active:         active,
		})
	}
	sort.Slice(depts, func(i, j int) bool { return depts[i].ExternalID < depts[j].ExternalID })
	sort.Slice(users, func(i, j int) bool { return users[i].ExternalID < users[j].ExternalID })
	return &SyncDirectory{Departments: depts, Users: users}, nil
}
