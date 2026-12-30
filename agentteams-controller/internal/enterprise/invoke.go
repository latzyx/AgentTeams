package enterprise

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

func (c chatRequest) valid(name string) bool {
	if c.Model != name || len(c.Messages) == 0 || len(c.Messages) > 64 || c.Messages[len(c.Messages)-1].Role != "user" {
		return false
	}
	for _, m := range c.Messages {
		switch m.Role {
		case "system", "developer", "assistant", "user":
		default:
			return false
		}
		if strings.TrimSpace(m.Content) == "" {
			return false
		}
	}
	return true
}

func (s *Service) invocation(mw *auth.Middleware) http.Handler {
	call := http.HandlerFunc(s.invoke)
	human := s.browser(mw.Authenticate(call))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) > 1 {
			fail(w, 401, "请使用唯一的调用凭据")
			return
		}
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "+keyPrefix) {
			call.ServeHTTP(w, r)
			return
		}
		human.ServeHTTP(w, r)
	})
}

func (s *Service) caller(r *http.Request, rec endpointRecord) (string, string, bool) {
	if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "+keyPrefix); ok {
		hash := digest(keyPrefix + raw)
		for _, key := range rec.Keys {
			if key.ID == hash[:16] && s.now().Before(key.Expires) && subtle.ConstantTimeCompare([]byte(rec.Hashes[key.ID]), []byte(hash)) == 1 {
				return key.ID, "api-key", true
			}
		}
		return "unknown", "api-key", false
	}
	c := auth.CallerFromContext(r.Context())
	if c == nil {
		return "anonymous", "anonymous", false
	}
	if c.Role == auth.RoleAdmin {
		return c.Username, c.Role, true
	}
	dept := s.departmentFor(r.Context(), c)
	if dept == 0 {
		return c.Username, c.Role, false
	}
	epochs, err := s.departmentEpochs(r.Context())
	return c.Username, c.Role, err == nil && s.permits(rec, dept, epochs)
}

func (s *Service) acquire(rec endpointRecord) func() {
	s.trafficMu.Lock()
	defer s.trafficMu.Unlock()
	if s.inFlight[rec.Name] >= rec.MaxConcurrent {
		return nil
	}
	s.inFlight[rec.Name]++
	return func() {
		s.trafficMu.Lock()
		defer s.trafficMu.Unlock()
		s.inFlight[rec.Name]--
		if s.inFlight[rec.Name] == 0 {
			delete(s.inFlight, rec.Name)
		}
	}
}

func (s *Service) invoke(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !namePattern.MatchString(name) {
		fail(w, 404, "Endpoint 不可用")
		return
	}
	var rec endpointRecord
	ctx := r.Context()
	if _, err := s.read(ctx, "endpoint", name, &rec); err != nil {
		writeFailure(w, err)
		return
	}
	who, role, allowed := s.caller(r, rec)
	if !allowed {
		s.record(ctx, who, role, "endpoint_denied", name, "unauthorized")
		fail(w, 403, "无权调用该 Endpoint")
		return
	}
	v, ok := rec.version(rec.Active)
	if !ok || !rec.Enabled || rec.Name != name {
		fail(w, 404, "Endpoint 不可用")
		return
	}
	var in chatRequest
	if !input(w, r, &in) {
		return
	}
	if !in.valid(name) {
		fail(w, 400, "model 必须是 Endpoint 名称，messages 为 1 至 64 条文本消息，末条角色为 user")
		return
	}
	release := s.acquire(rec)
	if release == nil {
		w.Header().Set("Retry-After", "1")
		fail(w, 429, "Endpoint 并发已满")
		return
	}
	defer release()
	outcome := "unavailable"
	defer func() {
		s.record(ctx, who, role, "endpoint_invoke", name, fmt.Sprintf("version=%s result=%s", v.Version, outcome))
	}()
	d, err := s.resolve(ctx, v, rec.WorkerKeys[v.Version])
	if err != nil {
		fail(w, 503, "目标已变更或尚未就绪，请联系发布管理员")
		return
	}
	in.Model = d.model
	data, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(data))
	if err != nil {
		fail(w, 503, "目标不可用")
		return
	}
	req.Host = d.host
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.credential)
	if in.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	// Never retry a model invocation, including on a network error. It may
	// already have consumed tokens or triggered an upstream action.
	res, err := d.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			fail(w, 504, "目标响应超时")
			return
		}
		fail(w, 502, "无法连接发布目标")
		return
	}
	defer res.Body.Close()
	if res.StatusCode == 429 {
		outcome = "busy"
		w.Header().Set("Retry-After", "1")
		fail(w, 429, "目标繁忙")
		return
	}
	if res.StatusCode != 200 {
		fail(w, 502, "发布目标调用失败")
		return
	}
	w.Header().Set("X-AgentTeams-Version", v.Version)
	if in.Stream {
		if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
			fail(w, 502, "目标未返回事件流")
			return
		}
		if err := streamChat(w, res.Body, name, d.credential); err != nil {
			outcome = "stream_interrupted"
			return
		}
	} else {
		raw, err := io.ReadAll(io.LimitReader(res.Body, (4<<20)+1))
		result, ok := chatResponse(raw, name, d.credential)
		if err != nil || len(raw) > 4<<20 || !ok {
			fail(w, 502, "目标响应无效或超出限制")
			return
		}
		httputil.WriteJSON(w, 200, result)
	}
	outcome = "ok"
}

// The public model name and authentication remain stable across promotions.
// Pass only completion fields, never upstream response headers or diagnostics.
func chatResponse(data []byte, name, secret string) (map[string]any, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || obj["error"] != nil {
		return nil, false
	}
	var choices []map[string]any
	if json.Unmarshal(obj["choices"], &choices) != nil || choices == nil {
		return nil, false
	}
	out := map[string]any{"model": name, "choices": choices}
	for _, k := range []string{"id", "created", "object", "usage"} {
		if raw := obj[k]; raw != nil {
			out[k] = raw
		}
	}
	encoded, _ := json.Marshal(out)
	if secret != "" && bytes.Contains(encoded, []byte(secret)) {
		return nil, false
	}
	return out, true
}

func streamChat(w http.ResponseWriter, body io.Reader, name, secret string) error {
	scanner := bufio.NewScanner(io.LimitReader(body, 16<<20))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	started := false
	write := func(data string) error {
		if !started {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Accel-Buffering", "no")
			started = true
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return err
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return nil
	}
	for scanner.Scan() {
		value, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "[DONE]" && started {
			return write(value)
		}
		event, ok := chatResponse([]byte(value), name, secret)
		if !ok {
			break
		}
		data, _ := json.Marshal(event)
		if err := write(string(data)); err != nil {
			return err
		}
	}
	if started {
		_ = write(`{"error":{"message":"upstream stream interrupted"}}`)
	} else {
		fail(w, 502, "目标未返回有效事件")
	}
	return errors.New("incomplete upstream stream")
}
