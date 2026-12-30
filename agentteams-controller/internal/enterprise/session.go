package enterprise

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	stateCookie    = "__Secure-at-wecom-state"
	ticketCookie   = "__Host-at-wecom-ticket"
	dashboardLogin = "/dashboard/api/auth/wecom/"
	callbackPath   = Base + "/wecom/callback"
)

var sessionID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var errSession = errors.New("invalid or expired enterprise session")

type session struct {
	ID      string    `json:"id"`
	Human   string    `json:"human"`
	Kind    string    `json:"kind"`
	Issued  time.Time `json:"issued"`
	Expires time.Time `json:"expires"`
}

type sessionRecord struct {
	session
	Hash    string `json:"hash"`
	Binding string `json:"binding"`
	Parent  string `json:"parent,omitempty"`
}

type sessionDetails struct {
	session
	DisplayName string `json:"displayName"`
	UserID      string `json:"userId"`
}

func (r sessionRecord) hasParent(browser sessionRecord) bool {
	return r.Kind == "api" && r.Parent == browser.ID && browser.Kind == "browser" &&
		browser.Human == r.Human && browser.Binding == r.Binding && !r.Expires.After(browser.Expires)
}

func sessionBinding(h *v1.Human) string {
	// A re-enabled employee must sign in again. No access token may outlive
	// deletion, reassignment of the external identity or offboarding.
	return digest([]any{h.UID, h.Spec.IdentitySource, h.Status.MatrixUserID, h.Annotations[epochKey]})
}

func (s *Service) managedHuman(ctx context.Context, name string) (*v1.Human, error) {
	var h v1.Human
	if s.Directory == nil || s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &h) != nil ||
		!s.owns(&h) || !s.managed(&h) || !h.DeletionTimestamp.IsZero() || h.Suspended() || h.Status.MatrixUserID == "" || h.Status.Phase != "Active" {
		return nil, errSession
	}
	return &h, nil
}

func (s *Service) lookupSession(ctx context.Context, raw string) (sessionRecord, *corev1.Secret, *v1.Human, error) {
	var rec sessionRecord
	if !strings.HasPrefix(raw, SessionPrefix) || len(raw) != len(SessionPrefix)+43 {
		return rec, nil, nil, errSession
	}
	hash := digest(raw)
	sec, err := s.read(ctx, "session", hash[:32], &rec)
	if err != nil || rec.ID != hash[:32] || subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(hash)) != 1 || !s.now().Before(rec.Expires) {
		return rec, nil, nil, errSession
	}
	// Revocation of a browser session immediately invalidates every token
	// issued from it, even if a token was being created during logout.
	if rec.Kind != "browser" {
		var parent sessionRecord
		if !sessionID.MatchString(rec.Parent) {
			return rec, nil, nil, errSession
		}
		if _, err := s.read(ctx, "session", rec.Parent, &parent); err != nil || !rec.hasParent(parent) {
			return rec, nil, nil, errSession
		}
	}
	h, err := s.managedHuman(ctx, rec.Human)
	if err != nil || rec.Binding != sessionBinding(h) {
		return rec, nil, nil, errSession
	}
	return rec, sec, h, nil
}

func (s *Service) Authenticate(ctx context.Context, token string) (*auth.CallerIdentity, error) {
	_, _, h, err := s.lookupSession(ctx, token)
	if err != nil {
		return nil, err
	}
	// Use the normal scoped reader for Team membership, never an unfiltered
	// APIReader list in a namespace shared by multiple Controllers.
	return auth.ResolveHumanIdentity(ctx, s.Client, s.Namespace, h, h.Status.MatrixUserID)
}

// ForMatrix is applied only to handlers that make calls on behalf of a
// Matrix user. Keep Controller credentials out of homeserver requests. The
// original header is left untouched for upstream middleware and auditing.
func (s *Service) ForMatrix(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasPrefix(token, keyPrefix) {
			fail(w, 401, "需要用户身份")
			return
		}
		if !strings.HasPrefix(token, SessionPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		_, _, h, err := s.lookupSession(ctx, token)
		c := auth.CallerFromContext(ctx)
		if err != nil || !bearer || s.MatrixToken == nil || len(r.Header.Values("Authorization")) != 1 ||
			c != nil && (c.Username != h.Name || c.MatrixUserID != h.Status.MatrixUserID) {
			fail(w, 401, "企业会话无效")
			return
		}
		matrixToken, err := s.MatrixToken(ctx, h)
		if err != nil || matrixToken == "" {
			fail(w, 503, "暂时无法获取本人的 Matrix 身份")
			return
		}
		clone := r.Clone(r.Context())
		clone.Header.Set("Authorization", "Bearer "+matrixToken)
		next.ServeHTTP(w, clone)
	})
}

func (s *Service) newSession(ctx context.Context, h *v1.Human, parent string, expires time.Time) (string, error) {
	kind := "browser"
	if parent != "" {
		kind = "api"
	}
	return s.createCredential(ctx, h, SessionPrefix+randomID(), kind, parent, expires)
}

func (s *Service) createCredential(ctx context.Context, h *v1.Human, raw, kind, parent string, expires time.Time) (string, error) {
	hash := digest(raw)
	rec := sessionRecord{session: session{ID: hash[:32], Human: h.Name, Kind: kind, Issued: s.now(), Expires: expires}, Hash: hash, Binding: sessionBinding(h), Parent: parent}
	obj, err := s.read(ctx, "session", rec.ID, &sessionRecord{})
	if err != nil || obj.ResourceVersion != "" {
		return "", errStore
	}
	if err := s.save(ctx, obj, rec); err != nil {
		return "", err
	}
	return raw, nil
}

func cookie(w http.ResponseWriter, name, path, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Path: path, Value: value, MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	if s.Directory == nil {
		fail(w, 503, "未配置企业微信自建应用")
		return
	}
	nonce := strconv.FormatInt(s.now().Unix(), 10) + "." + randomID()
	cookie(w, stateCookie, callbackPath, nonce, 300)
	inApp := strings.Contains(strings.ToLower(r.UserAgent()), "wxwork")
	http.Redirect(w, r, s.Directory.LoginURL(s.Origin+callbackPath, digest(nonce), inApp), http.StatusFound)
}

func (s *Service) callback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(stateCookie)
	cookie(w, stateCookie, callbackPath, "", -1)
	q := r.URL.Query()
	if s.Directory == nil || err != nil || len(q["state"]) != 1 || len(q["code"]) != 1 || q.Get("code") == "" || len(q.Get("code")) > 1024 ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(digest(c.Value))) != 1 {
		fail(w, 400, "登录请求无效，请重新扫码")
		return
	}
	stamp, nonce, _ := strings.Cut(c.Value, ".")
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if age := s.now().Unix() - seconds; err != nil || len(nonce) != 43 || age < 0 || age >= 300 {
		fail(w, 400, "登录已过期，请重新扫码")
		return
	}
	ctx := r.Context()
	m, err := s.Directory.Authenticate(ctx, q.Get("code"))
	if err != nil || !m.Active {
		s.record(ctx, "anonymous", "anonymous", "wecom_login_denied", "wecom", "identity verification failed")
		fail(w, 403, "无法验证企业微信成员身份，请确认账号已激活且在应用可见范围内")
		return
	}
	h, err := s.managedHuman(ctx, s.humanName(m.UserID))
	if err != nil || h.Spec.IdentitySource.Subject != m.UserID || memberDepartment(h) != m.DepartmentID {
		s.record(ctx, s.humanName(m.UserID), auth.RoleHuman, "wecom_login_denied", "wecom", "directory mismatch")
		fail(w, 403, "账号未同步、已停用或主部门已变更，请联系管理员重新同步")
		return
	}
	// A browser gets only a one-time handoff, never a Controller bearer.
	ticket, err := s.createCredential(ctx, h, randomID(), "ticket", "", s.now().Add(time.Minute))
	if err != nil {
		writeFailure(w, err)
		return
	}
	cookie(w, ticketCookie, "/", ticket, 60)
	http.Redirect(w, r, dashboardLogin, http.StatusSeeOther)
}

// exchange is called by the Dashboard server. Consume the ticket atomically
// before issuing a session, including when several replicas race to redeem it.
func (s *Service) exchange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Ticket string `json:"ticket"`
	}
	if !input(w, r, &in) {
		return
	}
	ctx := r.Context()
	hash := digest(in.Ticket)
	var ticket sessionRecord
	obj, err := s.read(ctx, "session", hash[:32], &ticket)
	if err != nil || len(in.Ticket) != 43 || ticket.Kind != "ticket" || ticket.Hash != hash || !s.now().Before(ticket.Expires) {
		fail(w, 401, "登录已过期，请重新登录")
		return
	}
	h, err := s.managedHuman(ctx, ticket.Human)
	if err != nil || ticket.Binding != sessionBinding(h) ||
		s.Client.Delete(ctx, obj, client.Preconditions{ResourceVersion: &obj.ResourceVersion, UID: &obj.UID}) != nil {
		fail(w, 401, "登录请求已失效")
		return
	}
	identity, err := auth.ResolveHumanIdentity(ctx, s.Client, s.Namespace, h, h.Status.MatrixUserID)
	if err != nil || identity == nil {
		fail(w, 403, "无法确认账号权限")
		return
	}
	token, err := s.newSession(ctx, h, "", s.now().Add(s.SessionTTL))
	if err != nil {
		writeFailure(w, err)
		return
	}
	s.record(ctx, h.Name, auth.RoleHuman, "wecom_login", h.Name, "browser")
	send(w, map[string]any{"token": token, "name": identity.Username, "matrixUserId": identity.MatrixUserID, "permissionLevel": identity.HumanPermissionLevel, "teams": identity.Teams})
}

func (s *Service) me(w http.ResponseWriter, r *http.Request) {
	c := auth.CallerFromContext(r.Context())
	if c == nil || c.Role != auth.RoleAdmin && c.Role != auth.RoleHuman {
		fail(w, 403, "需要用户身份")
		return
	}
	result := map[string]any{"name": c.Username, "admin": c.Role == auth.RoleAdmin, "teams": c.Teams, "workers": c.AccessibleWorkers, "wecom": false}
	if h, err := s.managedHuman(r.Context(), c.Username); err == nil && h.Status.MatrixUserID == c.MatrixUserID {
		result["departmentId"] = memberDepartment(h)
		result["displayName"] = h.Spec.DisplayName
		result["wecom"] = true
	}
	send(w, result)
}

func (s *Service) issueToken(w http.ResponseWriter, r *http.Request) {
	current, _, h, err := s.lookupSession(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil || current.Kind != "browser" {
		fail(w, 403, "请使用企业微信网页登录")
		return
	}
	expires := s.now().Add(30 * time.Minute)
	if current.Expires.Before(expires) {
		expires = current.Expires
	}
	token, err := s.newSession(r.Context(), h, current.ID, expires)
	if err != nil {
		writeFailure(w, err)
		return
	}
	s.audit(r.Context(), "enterprise_token_issued", h.Name, "api")
	send(w, map[string]any{"token": token, "expires": expires})
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request) {
	current, sec, _, err := s.lookupSession(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		fail(w, 401, "会话无效")
		return
	}
	if err := s.Client.Delete(r.Context(), sec); client.IgnoreNotFound(err) != nil {
		writeFailure(w, err)
		return
	}
	s.audit(r.Context(), "enterprise_logout", current.Human, current.Kind)
	w.WriteHeader(204)
}

func (s *Service) sessions(w http.ResponseWriter, r *http.Request) {
	out, _, err := s.sessionSnapshot(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Issued.After(out[j].Issued) })
	send(w, out)
}

// Use two bounded lists instead of a Human lookup per session. A directory
// transfer or suspension should immediately disappear from the active list.
func (s *Service) sessionSnapshot(ctx context.Context) ([]sessionDetails, []*corev1.Secret, error) {
	list, err := s.list(ctx, "session")
	if err != nil {
		return nil, nil, err
	}
	users := map[string]*v1.Human{}
	if len(list) > 0 && s.Directory != nil {
		var people v1.HumanList
		if err := s.Reader.List(ctx, &people, s.scope()...); err != nil {
			return nil, nil, errStore
		}
		for i := range people.Items {
			h := &people.Items[i]
			if s.managed(h) && h.DeletionTimestamp.IsZero() && !h.Suspended() {
				users[h.Name] = h
			}
		}
	}
	records := make([]sessionRecord, len(list))
	browsers := make(map[string]sessionRecord)
	for i := range list {
		rec := &records[i]
		obj := &list[i]
		if json.Unmarshal(obj.Data[documentKey], rec) != nil || !sessionID.MatchString(rec.ID) || obj.Name != s.recordName("session", rec.ID) {
			return nil, nil, errStore
		}
		if rec.Kind == "browser" {
			browsers[rec.ID] = *rec
		}
	}
	active := []sessionDetails{}
	var stale []*corev1.Secret
	now := s.now()
	for i, rec := range records {
		h := users[rec.Human]
		if rec.Kind == "ticket" && now.Before(rec.Expires) {
			continue
		}
		if !now.Before(rec.Expires) || rec.Kind != "browser" && !rec.hasParent(browsers[rec.Parent]) ||
			s.Directory != nil && (h == nil || rec.Binding != sessionBinding(h)) {
			stale = append(stale, &list[i])
			continue
		}
		if h != nil && h.Status.Phase == "Active" && h.Status.MatrixUserID != "" {
			active = append(active, sessionDetails{session: rec.session, DisplayName: h.Spec.DisplayName, UserID: h.Spec.IdentitySource.Subject})
		}
	}
	return active, stale, nil
}

func (s *Service) revokeSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !sessionID.MatchString(id) {
		fail(w, 400, "会话编号无效")
		return
	}
	var rec session
	obj, err := s.read(r.Context(), "session", id, &rec)
	if err != nil {
		writeFailure(w, err)
		return
	}
	if obj.ResourceVersion != "" {
		if err := s.Client.Delete(r.Context(), obj); err != nil && !apierrors.IsNotFound(err) {
			writeFailure(w, err)
			return
		}
		s.audit(r.Context(), "enterprise_session_revoked", rec.Human, rec.Kind)
	}
	w.WriteHeader(204)
}

func (s *Service) purgeSessions(ctx context.Context) error {
	_, stale, err := s.sessionSnapshot(ctx)
	if err != nil {
		return err
	}
	for _, obj := range stale {
		if err := s.Client.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			return errStore
		}
	}
	return nil
}
