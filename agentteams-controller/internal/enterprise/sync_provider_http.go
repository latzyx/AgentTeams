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
	RegisterSyncProvider(httpSyncProvider{})
}

// httpSyncProvider reads a directory from an HTTP JSON API.
//
// Options:
//   - url: single endpoint returning an object with departments/users arrays
//     at departmentsPath/usersPath (defaults "departments"/"users"), or
//   - departmentsUrl + usersUrl: separate endpoints returning arrays.
//   - method (GET|POST; default GET), body (JSON request body for POST),
//     departmentsPath, usersPath, apiKeyHeader (default X-API-Key),
//     timeoutSeconds (1-120, default 15).
//
// Credentials (optional): token (Bearer), apiKey (header), or
// username + password (HTTP Basic). Results are mapped with SyncMapping.
type httpSyncProvider struct{}

func (httpSyncProvider) Kind() string     { return SyncKindAPI }
func (httpSyncProvider) Provider() string { return "http" }

func (httpSyncProvider) Validate(cfg *SyncSource, _ map[string]string) error {
	single := strings.TrimSpace(cfg.Options["url"])
	depts := strings.TrimSpace(cfg.Options["departmentsUrl"])
	users := strings.TrimSpace(cfg.Options["usersUrl"])
	if single != "" && (depts != "" || users != "") {
		return fmt.Errorf("options.url 与 departmentsUrl/usersUrl 不能同时配置")
	}
	if single == "" && (depts == "" || users == "") {
		return fmt.Errorf("http 同步源需要 options.url，或同时提供 options.departmentsUrl 与 options.usersUrl")
	}
	for _, raw := range []string{single, depts, users} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("http 同步源 URL 无效：%s", raw)
		}
	}
	method := strings.ToUpper(strings.TrimSpace(cfg.Options["method"]))
	if method != "" && method != http.MethodGet && method != http.MethodPost {
		return fmt.Errorf("options.method 仅支持 GET 或 POST")
	}
	if _, err := httpTimeout(cfg.Options); err != nil {
		return err
	}
	if raw := strings.TrimSpace(cfg.Options["body"]); raw != "" && !json.Valid([]byte(raw)) {
		return fmt.Errorf("options.body 必须为有效 JSON")
	}
	return nil
}

func (httpSyncProvider) Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error) {
	timeout, err := httpTimeout(cfg.Options)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: timeout}

	single := strings.TrimSpace(cfg.Options["url"])
	deptsURL := strings.TrimSpace(cfg.Options["departmentsUrl"])
	usersURL := strings.TrimSpace(cfg.Options["usersUrl"])
	var deptRaw, userRaw any
	if single != "" && deptsURL == "" && usersURL == "" {
		doc, err := httpFetchJSON(reqCtx, client, single, cfg, creds)
		if err != nil {
			return nil, fmt.Errorf("请求 API 失败：%w", err)
		}
		deptsPath := strings.TrimSpace(cfg.Options["departmentsPath"])
		if deptsPath == "" {
			deptsPath = "departments"
		}
		usersPath := strings.TrimSpace(cfg.Options["usersPath"])
		if usersPath == "" {
			usersPath = "users"
		}
		deptRaw, _ = lookupPathAny(doc, deptsPath)
		userRaw, _ = lookupPathAny(doc, usersPath)
		if deptRaw == nil || userRaw == nil {
			return nil, fmt.Errorf("API 响应缺少 departments 或 users 列表")
		}
	} else {
		if deptsURL == "" || usersURL == "" {
			return nil, fmt.Errorf("http 同步源需要同时配置 departmentsUrl 与 usersUrl")
		}
		deptRaw, err = httpFetchJSON(reqCtx, client, deptsURL, cfg, creds)
		if err != nil {
			return nil, fmt.Errorf("请求部门 API 失败：%w", err)
		}
		if p := strings.TrimSpace(cfg.Options["departmentsPath"]); p != "" {
			deptRaw, _ = lookupPathAny(deptRaw, p)
		}
		userRaw, err = httpFetchJSON(reqCtx, client, usersURL, cfg, creds)
		if err != nil {
			return nil, fmt.Errorf("请求用户 API 失败：%w", err)
		}
		if p := strings.TrimSpace(cfg.Options["usersPath"]); p != "" {
			userRaw, _ = lookupPathAny(userRaw, p)
		}
	}
	deptRows, err := jsonObjectRows(deptRaw, "部门")
	if err != nil {
		return nil, err
	}
	userRows, err := jsonObjectRows(userRaw, "用户")
	if err != nil {
		return nil, err
	}
	return rowsToDirectory(deptRows, userRows, cfg.Mapping)
}

func httpTimeout(options map[string]string) (time.Duration, error) {
	raw := strings.TrimSpace(options["timeoutSeconds"])
	if raw == "" {
		return 15 * time.Second, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > 120 {
		return 0, fmt.Errorf("options.timeoutSeconds 必须为 1-120 的整数")
	}
	return time.Duration(n) * time.Second, nil
}

func httpFetchJSON(ctx context.Context, client *http.Client, target string, cfg *SyncSource, creds map[string]string) (any, error) {
	method := strings.ToUpper(strings.TrimSpace(cfg.Options["method"]))
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if method == http.MethodPost {
		raw := strings.TrimSpace(cfg.Options["body"])
		if raw == "" {
			raw = "{}"
		}
		body = bytes.NewReader([]byte(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := strings.TrimSpace(creds["token"]); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else if apiKey := strings.TrimSpace(creds["apiKey"]); apiKey != "" {
		header := strings.TrimSpace(cfg.Options["apiKeyHeader"])
		if header == "" {
			header = "X-API-Key"
		}
		req.Header.Set(header, apiKey)
	} else if user := strings.TrimSpace(creds["username"]); user != "" || strings.TrimSpace(creds["password"]) != "" {
		req.SetBasicAuth(user, creds["password"])
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("API 返回状态 %d", resp.StatusCode)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("API 响应不是有效 JSON：%w", err)
	}
	return out, nil
}

// lookupPathAny resolves a dot-separated path inside a decoded JSON document.
func lookupPathAny(v any, path string) (any, bool) {
	cur := v
	for _, part := range strings.Split(path, ".") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := lookupMapKey(m, part)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func jsonObjectRows(v any, label string) ([]map[string]any, error) {
	if v == nil {
		return nil, fmt.Errorf("%s列表为空或不存在", label)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("%s列表必须为 JSON 数组", label)
	}
	rows := make([]map[string]any, 0, len(arr))
	for i, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s第 %d 项不是 JSON 对象", label, i+1)
		}
		rows = append(rows, m)
	}
	return rows, nil
}
