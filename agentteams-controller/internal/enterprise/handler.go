package enterprise

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

var (
	sessionIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
	ticketPattern    = regexp.MustCompile(`^[\w-]{43}$`)
)

// Handler serves the /api/v1/enterprise HTTP API.
type Handler struct {
	svc *Service
}

func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "服务器内部错误"
	var qe *quota.ExceededError
	if errors.As(err, &qe) {
		status := http.StatusTooManyRequests
		if qe.Overage == quota.OverageBlock || qe.Overage == quota.OverageDegrade {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{
			"error":     "quota_exceeded",
			"code":      "quota_exceeded",
			"message":   qe.Message,
			"dimension": qe.Dimension,
			"limit":     qe.Limit,
			"used":      qe.Used,
			"window":    qe.Window,
			"resetAt":   qe.ResetAt,
			"action":    qe.Action,
			"overage":   qe.Overage,
			"level":     qe.Level,
			"subject":   qe.Subject,
		})
		return
	}
	var e *Error
	if errors.As(err, &e) {
		status = e.Status
		message = e.Message
	}
	writeJSON(w, status, map[string]string{"error": message})
}

func decodeJSON(r *http.Request, dst any, limit int64) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	if err := dec.Decode(dst); err != nil {
		return errorf(http.StatusBadRequest, "请求格式无效")
	}
	// Reject trailing data after the first JSON value instead of silently
	// ignoring it (e.g. two concatenated objects).
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errorf(http.StatusBadRequest, "请求格式无效")
	}
	return nil
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
}

func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (*authpkg.CallerIdentity, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil {
		writeErr(w, errorf(http.StatusUnauthorized, "请先登录"))
		return nil, false
	}
	if !isAdminCaller(caller) {
		writeErr(w, errorf(http.StatusForbidden, "需要管理员权限"))
		return nil, false
	}
	return caller, true
}

func (h *Handler) requireCaller(w http.ResponseWriter, r *http.Request) (*authpkg.CallerIdentity, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil {
		writeErr(w, errorf(http.StatusUnauthorized, "请先登录"))
		return nil, false
	}
	return caller, true
}

// Options is public: it tells the dashboard login page whether WeCom SSO is
// configured.
func (h *Handler) Options(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"wecom": h.svc.WeComEnabled()})
}

func (h *Handler) WeComLogin(w http.ResponseWriter, r *http.Request) {
	if !h.svc.WeComEnabled() {
		writeErr(w, errorf(http.StatusNotFound, "企业微信登录未配置"))
		return
	}
	redirect := h.svc.Config().WeComRedirect
	if redirect == "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		host := r.Host
		if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
			host = forwarded
		}
		redirect = scheme + "://" + host + "/api/v1/enterprise/wecom/callback"
	}
	target, err := h.svc.StartLogin(redirect)
	if err != nil {
		writeErr(w, err)
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// WeComMockAuthorize emulates the WeCom SSO authorize screen for local mock
// deployments: it immediately redirects back with a mock code.
func (h *Handler) WeComMockAuthorize(w http.ResponseWriter, r *http.Request) {
	cfg := h.svc.Config()
	if !cfg.WeComMock || !h.svc.WeComEnabled() {
		writeErr(w, errorf(http.StatusNotFound, "未启用本地模拟企业微信"))
		return
	}
	state := r.URL.Query().Get("state")
	if state == "" || !h.svc.ValidLoginState(state) {
		http.Redirect(w, r, h.svc.FailRedirect(), http.StatusFound)
		return
	}
	user := strings.TrimSpace(r.URL.Query().Get("user"))
	if user == "" {
		user = h.defaultMockUser(r)
	}
	if user == "" {
		http.Redirect(w, r, h.svc.FailRedirect(), http.StatusFound)
		return
	}
	code := "mock:" + user
	http.Redirect(w, r, "/api/v1/enterprise/wecom/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), http.StatusFound)
}

// defaultMockUser chooses the default mock login identity: a synced active
// non-administrator member, never the mock administrator.
func (h *Handler) defaultMockUser(r *http.Request) string {
	mock, ok := h.svc.dir.(*MockDirectory)
	if !ok {
		return ""
	}
	users, _ := mock.Users(r.Context())
	state, _ := h.svc.cachedState(r.Context())
	if state != nil {
		for _, u := range users {
			for _, m := range state.Members {
				if m.UserID == u.UserID && m.Active && m.PermissionLevel != 1 {
					return u.UserID
				}
			}
		}
	}
	for _, u := range users {
		if u.UserID != "wecom-admin" {
			return u.UserID
		}
	}
	return ""
}

func (h *Handler) WeComCallback(w http.ResponseWriter, r *http.Request) {
	if !h.svc.WeComEnabled() {
		writeErr(w, errorf(http.StatusNotFound, "企业微信登录未配置"))
		return
	}
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if state == "" || !h.svc.ConsumeLoginState(state) || code == "" {
		http.Redirect(w, r, h.svc.FailRedirect(), http.StatusFound)
		return
	}
	ticket, err := h.svc.CompleteLogin(r.Context(), code)
	if err != nil {
		http.Redirect(w, r, h.svc.FailRedirect(), http.StatusFound)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "__Host-at-wecom-ticket",
		Value:    ticket,
		Path:     "/",
		MaxAge:   ticketCookieMaxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, h.svc.SuccessRedirect(), http.StatusSeeOther)
}

func (h *Handler) WeComExchange(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ticket string `json:"ticket"`
	}
	if err := decodeJSON(r, &body, 2048); err != nil {
		writeErr(w, err)
		return
	}
	if !ticketPattern.MatchString(body.Ticket) {
		writeErr(w, errorf(http.StatusUnauthorized, "登录凭据无效或已过期"))
		return
	}
	payload, _, err := h.svc.ExchangeTicket(r.Context(), body.Ticket)
	if err != nil {
		writeErr(w, errorf(http.StatusUnauthorized, "%s", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// Me returns the current enterprise caller identity (used by the dashboard
// middleware to validate enterprise sessions).
func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	teams := caller.Teams
	if teams == nil {
		teams = []string{}
	}
	workers := caller.AccessibleWorkers
	if workers == nil {
		workers = []string{}
	}
	caps := caller.Capabilities
	if caps == nil {
		caps = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":              caller.Username,
		"permissionLevel":   caller.HumanPermissionLevel,
		"accessibleTeams":   teams,
		"accessibleWorkers": workers,
		"capabilities":      caps,
	})
}

func (h *Handler) Logout(w http.ResponseWriter, r *http.Request) {
	revoked, err := h.svc.LogoutContext(r.Context(), bearer(r))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !revoked {
		writeErr(w, errorf(http.StatusUnauthorized, "企业会话已失效"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// MatrixProxy exposes the Matrix CS API under /api/v1/enterprise/matrix for
// WeCom-authenticated dashboard sessions. Only Matrix client/media paths are
// forwarded. Without a Matrix token it answers the offline mock only in
// explicit mock mode; production returns an error instead of fake data.
func (h *Handler) MatrixProxy(w http.ResponseWriter, r *http.Request) {
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil && caller.Role == RoleEndpointKey {
		writeErr(w, errorf(http.StatusForbidden, "Endpoint 调用密钥不可访问 Matrix 代理"))
		return
	}
	sess, err := h.svc.MatrixSession(r.Context(), bearer(r))
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "企业会话无效或已失效"})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/enterprise/matrix")
	if path == "" {
		path = "/"
	}
	if !allowedMatrixProxyPath(path) {
		writeErr(w, errorf(http.StatusNotFound, "不支持的 Matrix 路径"))
		return
	}
	if sess.MatrixToken == "" {
		if !h.svc.Config().MockMode {
			writeErr(w, errorf(http.StatusBadGateway, "Matrix 会话令牌不可用"))
			return
		}
		writeJSON(w, http.StatusOK, mockMatrixResponse(path, sess.MatrixUserID))
		return
	}
	target := strings.TrimRight(h.svc.Config().MatrixServer, "/") + path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if r.Body != nil {
		body = io.LimitReader(r.Body, 4<<20)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Matrix 上游地址无效"})
		return
	}
	req.Header.Set("Authorization", "Bearer "+sess.MatrixToken)
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := h.svc.httpClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Matrix 上游服务不可用"})
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 4<<20))
}

func allowedMatrixProxyPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return false
	}
	return strings.HasPrefix(path, "/_matrix/client/") ||
		strings.HasPrefix(path, "/_matrix/media/") ||
		strings.HasPrefix(path, "/_matrix/client/versions")
}

func mockMatrixResponse(path, userID string) any {
	switch {
	case strings.Contains(path, "/whoami"):
		return map[string]string{"user_id": userID}
	case strings.Contains(path, "/sync"):
		return map[string]any{"next_batch": "s0", "rooms": map[string]any{"join": map[string]any{}}, "presence": map[string]any{}}
	case strings.Contains(path, "/joined_rooms"):
		return map[string]any{"joined_rooms": []string{}}
	default:
		return map[string]any{}
	}
}

// ---------- Organization ----------

func (h *Handler) Organization(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	org, err := h.svc.OrganizationFor(r.Context(), caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (h *Handler) OrganizationPreview(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	var body struct {
		Rules *[]Rule `json:"rules"`
	}
	if err := decodeJSON(r, &body, 128<<10); err != nil {
		writeErr(w, err)
		return
	}
	plan, err := h.svc.Preview(r.Context(), body.Rules)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (h *Handler) OrganizationSync(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		Revision           string  `json:"revision"`
		Rules              *[]Rule `json:"rules"`
		ConfirmOffboarding bool    `json:"confirmOffboarding"`
	}
	if err := decodeJSON(r, &body, 128<<10); err != nil {
		writeErr(w, err)
		return
	}
	plan, err := h.svc.Sync(r.Context(), body.Revision, body.Rules, body.ConfirmOffboarding)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_org_sync", "organization", "members="+strconv.Itoa(plan.Total))
	writeJSON(w, http.StatusOK, plan)
}

func (h *Handler) Resources(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	res, err := h.svc.ResourcesFor(r.Context(), caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------- Enterprise agent team sharing ----------

func (h *Handler) AgentShares(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	list, err := h.svc.ListAgentShares(r.Context(), caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) AgentSharesForAgent(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	list, err := h.svc.SharesForAgent(r.Context(), caller, r.PathValue("kind"), r.PathValue("name"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) TeamSharedAgents(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	list, err := h.svc.SharedAgentsForTeam(r.Context(), caller, r.PathValue("team"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) CreateAgentShare(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		AgentKind  string `json:"agentKind"`
		AgentName  string `json:"agentName"`
		Team       string `json:"team"`
		Permission string `json:"permission"`
	}
	if err := decodeJSON(r, &body, 8<<10); err != nil {
		writeErr(w, err)
		return
	}
	share, err := h.svc.CreateAgentShare(r.Context(), body.AgentKind, body.AgentName, body.Team, body.Permission)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_agent_share_create", share.AgentKind+"/"+share.AgentName, "team="+share.Team+" permission="+share.Permission)
	writeJSON(w, http.StatusCreated, share)
}

func (h *Handler) UpdateAgentShare(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		Permission string `json:"permission"`
		Revision   string `json:"revision"`
	}
	if err := decodeJSON(r, &body, 8<<10); err != nil {
		writeErr(w, err)
		return
	}
	kind, name, team := r.PathValue("kind"), r.PathValue("name"), r.PathValue("team")
	share, err := h.svc.UpdateAgentShare(r.Context(), kind, name, team, body.Permission, body.Revision)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_agent_share_update", share.AgentKind+"/"+share.AgentName, "team="+share.Team+" permission="+share.Permission)
	writeJSON(w, http.StatusOK, share)
}

func (h *Handler) DeleteAgentShare(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	kind, name, team := r.PathValue("kind"), r.PathValue("name"), r.PathValue("team")
	if err := h.svc.DeleteAgentShare(r.Context(), kind, name, team, r.URL.Query().Get("revision")); err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_agent_share_delete", kind+"/"+name, "team="+team)
	w.WriteHeader(http.StatusNoContent)
}

// ---------- Sessions ----------

func (h *Handler) Sessions(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	sessions, err := h.svc.ListSessionsContext(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (h *Handler) DeleteSession(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !sessionIDPattern.MatchString(id) {
		writeErr(w, errorf(http.StatusBadRequest, "会话编号无效"))
		return
	}
	revoked, err := h.svc.RevokeSessionContext(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !revoked {
		writeErr(w, errorf(http.StatusNotFound, "会话不存在"))
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_session_revoke", id, "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) SessionToken(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	session, err := h.svc.IssueAPITokenContext(r.Context(), caller, bearer(r))
	if err != nil {
		writeErr(w, errorf(http.StatusUnauthorized, "%s", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"token":   session.Token,
		"expires": session.Expires.UTC().Format(time.RFC3339),
	})
}

// ---------- Endpoints ----------

func (h *Handler) Endpoints(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	list, err := h.svc.ListEndpoints(r.Context(), caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) MutateEndpoint(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var req EndpointRequest
	if err := decodeJSON(r, &req, 128<<10); err != nil {
		writeErr(w, err)
		return
	}
	result, err := h.svc.MutateEndpoint(r.Context(), r.PathValue("name"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_endpoint_"+req.Action, r.PathValue("name"), "version="+req.Version)
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeErr(w, errorf(http.StatusBadRequest, "读取请求失败"))
		return
	}
	data, status, err := h.svc.ChatCompletions(r.Context(), r.PathValue("name"), body, caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (h *Handler) requireFeature(w http.ResponseWriter, enabled bool, name string) bool {
	if !enabled {
		writeErr(w, errorf(http.StatusNotFound, "%s 未启用", name))
		return false
	}
	return true
}

// ---------- MCP tool grants ----------

// MCPProxy is the enforced tool-call execution path: workers route MCP JSON-RPC
// requests here and tools/call is checked against their tool grant.
func (h *Handler) MCPProxy(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().MCPEnabled, "MCP 工具策略") {
		return
	}
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeErr(w, errorf(http.StatusBadRequest, "读取请求失败"))
		return
	}
	worker := r.PathValue("worker")
	if worker == "" {
		worker = r.URL.Query().Get("worker")
	}
	data, status, err := h.svc.MCPProxy(r.Context(), caller, r.PathValue("server"), worker, body)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (h *Handler) MCPPolicies(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().MCPEnabled, "MCP 工具策略") {
		return
	}
	caller, ok := h.requireCaller(w, r)
	if !ok {
		return
	}
	policies, err := h.svc.MCPPoliciesFor(r.Context(), caller)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policies)
}

func (h *Handler) MCPTools(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().MCPEnabled, "MCP 工具策略") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	tools, err := h.svc.MCPTools(r.Context(), r.PathValue("server"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tools)
}

func (h *Handler) MCPGrant(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().MCPEnabled, "MCP 工具策略") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		Revision string   `json:"revision"`
		Tools    []string `json:"tools"`
	}
	if err := decodeJSON(r, &body, 64<<10); err != nil {
		writeErr(w, err)
		return
	}
	policy, err := h.svc.MCPGrant(r.Context(), r.PathValue("server"), r.PathValue("worker"), body.Revision, body.Tools)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_mcp_grant", r.PathValue("server")+"/"+r.PathValue("worker"), "tools="+strings.Join(policy.Tools, ","))
	writeJSON(w, http.StatusOK, policy)
}

// ---------- Cloud hosting, VPC, remote agents, custom images ----------

func (h *Handler) Cloud(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	info, err := h.svc.CloudInfo(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (h *Handler) CreateVPC(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var req VPCRequest
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, err)
		return
	}
	vpc, err := h.svc.CreateVPC(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_vpc_create", vpc.ID, "name="+vpc.Name)
	writeJSON(w, http.StatusCreated, vpc)
}

func (h *Handler) DeleteVPC(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteVPC(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_vpc_delete", r.PathValue("id"), "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) VPCConnectivity(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	info, err := h.svc.VPCConnectivity(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (h *Handler) RemoteAgents(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	list, err := h.svc.RemoteAgents(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) RegisterRemoteAgent(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var req RemoteAgentRequest
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, err)
		return
	}
	agent, err := h.svc.RegisterRemoteAgent(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_remote_agent_register", agent.Name, "runtime="+agent.Runtime)
	writeJSON(w, http.StatusCreated, agent)
}

func (h *Handler) DeleteRemoteAgent(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteRemoteAgent(r.Context(), r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_remote_agent_delete", r.PathValue("name"), "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) Images(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	list, err := h.svc.Images(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *Handler) RegisterImage(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var req ImageRequest
	if err := decodeJSON(r, &req, 64<<10); err != nil {
		writeErr(w, err)
		return
	}
	image, err := h.svc.RegisterImage(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_image_register", image.Name, "image="+image.Image)
	writeJSON(w, http.StatusCreated, image)
}

func (h *Handler) DeleteImage(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().CloudEnabled, "云托管与 VPC") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteImage(r.Context(), r.PathValue("name")); err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_image_delete", r.PathValue("name"), "")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- Autoscale ----------

func (h *Handler) Autoscale(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().AutoscaleEnabled, "弹性伸缩") {
		return
	}
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	status, err := h.svc.GetAutoscale(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) PutAutoscale(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().AutoscaleEnabled, "弹性伸缩") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var policy AutoscalePolicy
	if err := decodeJSON(r, &policy, 64<<10); err != nil {
		writeErr(w, err)
		return
	}
	status, err := h.svc.PutAutoscale(r.Context(), policy)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.svc.RecordAudit(r.Context(), caller, "enterprise_autoscale_update", "autoscale", "enabled="+strconv.FormatBool(policy.Enabled))
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) EvaluateAutoscale(w http.ResponseWriter, r *http.Request) {
	if !h.requireFeature(w, h.svc.Config().AutoscaleEnabled, "弹性伸缩") {
		return
	}
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	status, err := h.svc.EvaluateAutoscale(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	if status.Applied {
		h.svc.RecordAudit(r.Context(), caller, "enterprise_autoscale_apply", "autoscale", "desired="+strconv.Itoa(status.DesiredWorkers)+" changed="+strconv.Itoa(status.Scaled))
	}
	writeJSON(w, http.StatusOK, status)
}
