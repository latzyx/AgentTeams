package enterprise

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDingTalkSyncProvider(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/gettoken"):
			if r.URL.Query().Get("appkey") != "key-1" || r.URL.Query().Get("appsecret") != "sec-1" {
				json.NewEncoder(w).Encode(map[string]any{"errcode": 40035, "errmsg": "bad appkey"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "access_token": "tok-1"})
		case strings.Contains(r.URL.Path, "department/listsub"):
			var body struct {
				DeptID int `json:"dept_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.URL.Query().Get("access_token") != "tok-1" {
				json.NewEncoder(w).Encode(map[string]any{"errcode": 88, "errmsg": "invalid token"})
				return
			}
			var out []map[string]any
			switch body.DeptID {
			case 1:
				out = []map[string]any{
					{"dept_id": 10, "parent_id": 1, "name": "研发部"},
					{"dept_id": 11, "parent_id": 1, "name": "销售部"},
				}
			case 10, 11:
				out = []map[string]any{}
			default:
				out = []map[string]any{}
			}
			json.NewEncoder(w).Encode(map[string]any{"errcode": 0, "result": out})
		case strings.Contains(r.URL.Path, "user/list"):
			var body struct {
				DeptID int `json:"dept_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var list []map[string]any
			switch body.DeptID {
			case 10:
				list = []map[string]any{
					{"userid": "u1", "name": "张三", "title": "工程师", "active": true, "dept_id_list": []int{10, 11}},
				}
			case 11:
				list = []map[string]any{
					{"userid": "u2", "name": "李四", "title": "销售", "active": false, "dept_id_list": []int{11}},
				}
			}
			json.NewEncoder(w).Encode(map[string]any{
				"errcode": 0,
				"result":  map[string]any{"has_more": false, "list": list},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := dingtalkSyncProvider{}
	cfg := &SyncSource{Kind: SyncKindIM, Provider: "dingtalk", Options: map[string]string{"apiBase": srv.URL}}
	if err := p.Validate(cfg, map[string]string{"appKey": "key-1", "appSecret": "sec-1"}); err != nil {
		t.Fatalf("validate: %v", err)
	}
	dir, err := p.Fetch(ctx, cfg, map[string]string{"appKey": "key-1", "appSecret": "sec-1"})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(dir.Departments) != 2 {
		t.Fatalf("departments = %d, want 2", len(dir.Departments))
	}
	if dir.Departments[0].ExternalID != "10" || dir.Departments[0].ParentExternalID != "1" {
		t.Fatalf("first department = %+v", dir.Departments[0])
	}
	if len(dir.Users) != 2 {
		t.Fatalf("users = %d, want 2", len(dir.Users))
	}
	u1 := dir.Users[0]
	if u1.ExternalID != "u1" || u1.Name != "张三" || u1.Position != "工程师" || !u1.Active || u1.MainDepartment != "10" {
		t.Fatalf("user u1 = %+v", u1)
	}

	if err := p.Validate(cfg, map[string]string{"appKey": "key-1"}); err == nil {
		t.Fatal("expected missing appSecret to fail validation")
	}
}

func TestFeishuSyncProvider(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["app_id"] != "app-1" || body["app_secret"] != "sec-1" {
				json.NewEncoder(w).Encode(map[string]any{"code": 99991663, "msg": "bad app"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-1"})
		case strings.HasSuffix(r.URL.Path, "/contact/v3/departments"):
			if r.Header.Get("Authorization") != "Bearer t-1" {
				json.NewEncoder(w).Encode(map[string]any{"code": 99991661, "msg": "bad token"})
				return
			}
			if r.URL.Query().Get("parent_department_id") != "0" {
				json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"has_more": false, "items": []any{}}})
				return
			}
			if r.URL.Query().Get("page_token") == "" {
				json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
					"has_more": true, "page_token": "p2",
					"items": []map[string]any{{"department_id": "d1", "parent_department_id": "0", "name": "研发部", "order": "100"}},
				}})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"has_more": false,
				"items":    []map[string]any{{"department_id": "d2", "parent_department_id": "0", "name": "销售部", "order": "200"}},
			}})
		case strings.HasSuffix(r.URL.Path, "/contact/v3/users"):
			deptID := r.URL.Query().Get("department_id")
			var list []map[string]any
			if deptID == "d1" {
				list = []map[string]any{{
					"user_id": "u1", "name": "张三", "title": "工程师", "department_ids": []string{"d1", "d2"},
					"status": map[string]any{"is_activated": true, "is_frozen": false, "is_resigned": false},
				}}
			} else {
				list = []map[string]any{{
					"user_id": "u2", "name": "李四", "department_ids": []string{"d2"},
					"status": map[string]any{"is_activated": true, "is_frozen": true, "is_resigned": false},
				}}
			}
			json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"has_more": false, "items": list}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := feishuSyncProvider{}
	cfg := &SyncSource{Kind: SyncKindIM, Provider: "feishu", Options: map[string]string{"apiBase": srv.URL}}
	if err := p.Validate(cfg, map[string]string{"appId": "app-1", "appSecret": "sec-1"}); err != nil {
		t.Fatalf("validate: %v", err)
	}
	dir, err := p.Fetch(ctx, cfg, map[string]string{"appId": "app-1", "appSecret": "sec-1"})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(dir.Departments) != 2 {
		t.Fatalf("departments = %d, want 2 (paginated)", len(dir.Departments))
	}
	if dir.Departments[0].ExternalID != "d1" || dir.Departments[0].Order != 100 {
		t.Fatalf("first department = %+v", dir.Departments[0])
	}
	if len(dir.Users) != 2 {
		t.Fatalf("users = %d, want 2", len(dir.Users))
	}
	u1 := dir.Users[0]
	if u1.ExternalID != "u1" || !u1.Active || u1.MainDepartment != "d1" {
		t.Fatalf("user u1 = %+v", u1)
	}
	u2 := dir.Users[1]
	if u2.Active {
		t.Fatal("frozen user should be inactive")
	}
}

func TestSQLServerAndKingbaseDSN(t *testing.T) {
	p := &sqlSyncProvider{providerName: "sqlserver", driverName: "sqlserver"}
	cfg := &SyncSource{Options: map[string]string{
		"host": "db.example.local", "port": "1433", "database": "hr", "user": "hr",
	}}
	dsn, err := p.buildDSN(cfg, map[string]string{"password": "pw"})
	if err != nil {
		t.Fatalf("sqlserver dsn: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	if u.Scheme != "sqlserver" || u.Host != "db.example.local:1433" || u.User.Username() != "hr" {
		t.Fatalf("sqlserver dsn = %s", dsn)
	}
	if u.Query().Get("database") != "hr" {
		t.Fatalf("sqlserver database param = %s", u.Query().Get("database"))
	}

	kp := &sqlSyncProvider{providerName: "kingbase", driverName: "pgx"}
	kcfg := &SyncSource{Options: map[string]string{"host": "kb.local", "database": "hr", "user": "hr"}}
	dsn, err = kp.buildDSN(kcfg, map[string]string{"password": "pw"})
	if err != nil {
		t.Fatalf("kingbase dsn: %v", err)
	}
	if !strings.HasPrefix(dsn, "postgres://hr:pw@kb.local:5432/hr") {
		t.Fatalf("kingbase dsn = %s", dsn)
	}
	if !strings.Contains(dsn, "sslmode=disable") {
		t.Fatalf("kingbase dsn missing sslmode: %s", dsn)
	}
}

func TestDingTalkFeishuRegistered(t *testing.T) {
	for _, key := range []string{"im/dingtalk", "im/feishu", "database/kingbase", "database/sqlserver"} {
		if _, ok := lookupSyncProvider(strings.Split(key, "/")[0], strings.Split(key, "/")[1]); !ok {
			t.Fatalf("provider %s not registered", key)
		}
	}
	if _, ok := lookupSyncProvider("im", "wecom"); !ok {
		t.Fatal("im/wecom missing")
	}
}
