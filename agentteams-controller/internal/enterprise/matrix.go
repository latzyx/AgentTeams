package enterprise

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Only the Dashboard's chat operations are available with a WeCom session.
// In particular, never expose device management, login or token creation.
func (s *Service) registerMatrix(mux *http.ServeMux) {
	handler := s.limited(65*time.Second, s.ForMatrix(http.HandlerFunc(s.matrixRequest)))
	for _, pattern := range []string{
		"GET client/v3/sync", "GET client/v3/joined_rooms", "POST client/v3/search",
		"POST client/v3/join/{room}", "POST client/v3/rooms/{room}/leave",
		"GET client/v3/rooms/{room}/messages", "GET client/v3/rooms/{room}/state",
		"GET client/v3/rooms/{room}/members", "GET client/v3/rooms/{room}/joined_members",
		"GET client/v3/rooms/{room}/event/{event}", "GET client/v1/rooms/{room}/relations/{event}/{relation}",
		"GET client/v3/user/{user}/rooms/{room}/account_data/m.fully_read",
		"POST client/v3/rooms/{room}/read_markers", "POST client/v3/rooms/{room}/receipt/m.read/{event}",
		"PUT client/v3/rooms/{room}/typing/{user}", "PUT client/v3/rooms/{room}/redact/{event}/{tx}",
		"PUT client/v3/rooms/{room}/send/m.room.message/{tx}", "POST media/v3/upload",
	} {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" "+Base+"/matrix/_matrix/"+path, func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+SessionPrefix) {
				fail(w, 401, "需要企业会话")
				return
			}
			handler.ServeHTTP(w, r)
		})
	}
}

func (s *Service) matrixRequest(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(s.MatrixURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		fail(w, 503, "Matrix 未就绪")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, Base+"/matrix")
	for _, part := range strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Base+"/matrix/"), "/") {
		v, err := url.PathUnescape(part)
		if err != nil || v == "." || v == ".." || strings.ContainsAny(v, "/\\%\x00\r\n") {
			fail(w, 400, "Matrix 路径无效")
			return
		}
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawPath = ""
	q := r.URL.Query()
	q.Del("access_token")
	q.Del("user_id")
	q.Del("device_id")
	u.RawQuery = q.Encode()
	var body io.Reader
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		body = http.MaxBytesReader(w, r.Body, 64<<20)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), body)
	if err != nil {
		fail(w, 400, "Matrix 请求无效")
		return
	}
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	resp, err := s.http.Do(req)
	if err != nil {
		fail(w, 502, "Matrix 暂不可用")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		fail(w, 502, "Matrix 返回重定向")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
