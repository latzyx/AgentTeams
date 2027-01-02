package solodev

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

type Handler struct {
	Config ConfigStore
	// Env holds the process environment captured at startup: the fallback
	// layer of the stored > env > default precedence chain.
	Env EnvDefaults
	Service *Service
}

func NewHandler(svc *Service) *Handler {
	return &Handler{Service: svc, Env: EnvDefaultsFromOS()}
}

// projectFromRequest resolves the solo-dev project for a request: the
// {project} path value when the route carries one, otherwise the
// ?project= query parameter, otherwise the empty legacy default project.
func projectFromRequest(r *http.Request) string {
	if p := r.PathValue("project"); p != "" {
		return p
	}
	return strings.TrimSpace(r.URL.Query().Get("project"))
}

// scope returns the service view bound to the request's project. An
// invalid project name is a 400.
func (h *Handler) scope(r *http.Request) (*Service, error) {
	p := projectFromRequest(r)
	if p == "" {
		return h.Service, nil
	}
	if err := ValidateProject(p); err != nil {
		return nil, err
	}
	return h.Service.For(p), nil
}

func writeErr(w http.ResponseWriter, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		httputil.WriteError(w, ae.Status, ae.Message)
		return
	}
	httputil.WriteError(w, http.StatusInternalServerError, err.Error())
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (h *Handler) caller(r *http.Request, adminOnly bool) (*authpkg.CallerIdentity, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil {
		return nil, false
	}
	if adminOnly && caller.Role != authpkg.RoleAdmin && caller.HumanPermissionLevel != 1 {
		return nil, false
	}
	return caller, true
}

func decodeBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errorf(400, "请求体格式错误：%v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errorf(400, "请求体只能包含一个 JSON 对象")
	}
	return nil
}

func actorOf(caller *authpkg.CallerIdentity) string {
	if caller == nil {
		return "admin"
	}
	if caller.Username != "" {
		return caller.Username
	}
	return string(caller.Role)
}

// Projects lists named solo-dev projects that already have a persisted
// state document. The legacy default project is implicit and always rendered
// first by clients; it is addressed by omitting the project parameter.
func (h *Handler) Projects(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	out, err := h.Service.Projects(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"projects":    out,
		"defaultTeam": h.Service.stateTeam(),
	})
}

// BindInput is the repository binding request body: the repo source
// (kind remote / local-path / local-import / internal-bare plus url or
// path; credentials stay referenced, never embedded) and the base branch
// the loop merges back into.
type BindInput struct {
	Repo       RepoRef `json:"repo"`
	BaseBranch string  `json:"baseBranch,omitempty"`
}

// BindProject attaches the scoped project to its independent repository
// (admin only; requires the execution layer to be enabled).
func (h *Handler) BindProject(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in BindInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	cfg, err := svc.BindProject(r.Context(), exec.RepoSource(in.Repo), in.BaseBranch, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"execution": cfg})
}

// Binding returns the persisted execution binding of the scoped project.
func (h *Handler) Binding(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	cfg, err := svc.Binding(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"execution": cfg})
}

func (h *Handler) Overview(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Overview(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Handler) Requirements(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Requirements(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"requirements": out})
}

func (h *Handler) Requirement(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Requirement(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Handler) CreateRequirement(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in RequirementInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.CreateRequirement(r.Context(), in, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, out)
}

func (h *Handler) Intake(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in RequirementInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	if strings.TrimSpace(in.Source) == "" {
		in.Source = "im"
	}
	if strings.TrimSpace(in.Text) == "" && strings.TrimSpace(in.Title) == "" {
		writeErr(w, errorf(400, "IM 文本内容不能为空"))
		return
	}
	out, err := svc.CreateRequirement(r.Context(), in, actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, out)
}

func (h *Handler) Step(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Step(r.Context(), r.PathValue("id"), actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Handler) Run(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Run(r.Context(), r.PathValue("id"), actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Handler) Feedback(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var in FeedbackInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	in.Actor = actorOf(caller)
	out, err := svc.Feedback(r.Context(), r.PathValue("id"), in)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 201, out)
}

func (h *Handler) Skills(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Skills(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"skills": out})
}

func (h *Handler) Learning(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Learning(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"learning": out})
}

func (h *Handler) Workspace(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Workspace(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"files": out})
}

func (h *Handler) Demo(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.caller(r, true)
	if !ok {
		httputil.WriteError(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	svc, err := h.scope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	out, err := svc.Demo(r.Context(), actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}
