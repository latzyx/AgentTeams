package solodev

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type Handler struct {
	Service *Service
}

func NewHandler(svc *Service) *Handler { return &Handler{Service: svc} }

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

func (h *Handler) Overview(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.caller(r, false); !ok {
		httputil.WriteError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	out, err := h.Service.Overview(r.Context())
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
	out, err := h.Service.Requirements(r.Context())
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
	out, err := h.Service.Requirement(r.Context(), r.PathValue("id"))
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
	var in RequirementInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	out, err := h.Service.CreateRequirement(r.Context(), in, actorOf(caller))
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
	out, err := h.Service.CreateRequirement(r.Context(), in, actorOf(caller))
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
	out, err := h.Service.Step(r.Context(), r.PathValue("id"), actorOf(caller))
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
	out, err := h.Service.Run(r.Context(), r.PathValue("id"), actorOf(caller))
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
	var in FeedbackInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	in.Actor = actorOf(caller)
	out, err := h.Service.Feedback(r.Context(), r.PathValue("id"), in)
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
	out, err := h.Service.Skills(r.Context())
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
	out, err := h.Service.Learning(r.Context())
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
	out, err := h.Service.Workspace(r.Context())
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
	out, err := h.Service.Demo(r.Context(), actorOf(caller))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, out)
}
