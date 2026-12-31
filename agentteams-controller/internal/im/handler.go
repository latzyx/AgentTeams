package im

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

const maxAdminBody = 128 << 10

// Handler serves the /api/v1/im admin API and the public channel webhooks.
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

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "服务器内部错误"
	code := ErrorCode(status)
	if err != nil {
		var coded *Error
		if errors.As(err, &coded) {
			if coded.Status > 0 {
				status = coded.Status
			}
			message = coded.Message
			code = CodeOf(err)
		} else {
			status = StatusOf(err)
			code = ErrorCode(status)
			if status == http.StatusBadGateway {
				message = "上游 IM 平台请求失败"
			}
		}
	}
	writeJSON(w, status, map[string]string{"error": message, "code": code})
}

func decodeAdminJSON(r *http.Request, dst any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBody+1))
	if err != nil {
		return Errorf(http.StatusBadRequest, "读取请求失败")
	}
	if len(raw) > maxAdminBody {
		return Errorf(http.StatusRequestEntityTooLarge, "请求体过大")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(dst); err != nil {
		return Errorf(http.StatusBadRequest, "请求格式无效")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Errorf(http.StatusBadRequest, "请求格式无效")
	}
	return nil
}

func isAdmin(caller *authpkg.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	return caller.Role == authpkg.RoleAdmin || caller.HumanPermissionLevel == 1
}

func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (*authpkg.CallerIdentity, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil {
		writeError(w, Errorf(http.StatusUnauthorized, "请先登录"))
		return nil, false
	}
	if !isAdmin(caller) {
		writeError(w, Errorf(http.StatusForbidden, "需要管理员权限"))
		return nil, false
	}
	return caller, true
}

func actorName(caller *authpkg.CallerIdentity) string {
	if caller == nil {
		return ""
	}
	if caller.Username != "" {
		return caller.Username
	}
	if caller.MatrixUserID != "" {
		return caller.MatrixUserID
	}
	return caller.Role
}

// Options is the public feature probe polled by the dashboard.
func (h *Handler) Options(w http.ResponseWriter, r *http.Request) {
	platforms := Platforms()
	if !h.svc.Config().MockMode {
		filtered := platforms[:0]
		for _, p := range platforms {
			if p != PlatformMock {
				filtered = append(filtered, p)
			}
		}
		platforms = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":        h.svc.Enabled(),
		"mock":           h.svc.Config().MockMode,
		"platforms":      platforms,
		"callbackBase":   h.svc.Config().CallbackBase,
		"reloadable":     h.svc.Config().ConfigFile != "" || h.svc.Config().ChannelsJSON != "",
		"maxMessageBody": maxMessageBodyLen,
	})
}

// ListChannels handles GET /api/v1/im/channels.
func (h *Handler) ListChannels(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	channels, err := h.svc.Channels(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": channels})
}

// GetChannel handles GET /api/v1/im/channels/{id}.
func (h *Handler) GetChannel(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	view, err := h.svc.Channel(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// PutChannel handles PUT /api/v1/im/channels/{id}.
func (h *Handler) PutChannel(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var input ChannelInput
	if err := decodeAdminJSON(r, &input); err != nil {
		writeError(w, err)
		return
	}
	view, err := h.svc.PutChannel(r.Context(), r.PathValue("id"), input, actorName(caller))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// DeleteChannel handles DELETE /api/v1/im/channels/{id}.
func (h *Handler) DeleteChannel(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	if err := h.svc.DeleteChannel(r.Context(), r.PathValue("id"), actorName(caller)); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ChannelHealth handles GET /api/v1/im/channels/{id}/health.
func (h *Handler) ChannelHealth(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	status, err := h.svc.Health(r.Context(), r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// SendMessage handles POST /api/v1/im/messages (explicit outbound send).
func (h *Handler) SendMessage(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	var body struct {
		ChannelID string         `json:"channelId"`
		Target    OutboundTarget `json:"target"`
		Text      string         `json:"text"`
		Title     string         `json:"title,omitempty"`
		Format    string         `json:"format,omitempty"`
		ReplyTo   string         `json:"replyTo,omitempty"`
	}
	if err := decodeAdminJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	result, err := h.svc.Send(r.Context(), body.ChannelID, body.Target, OutboundMessage{Text: body.Text, Title: body.Title, Format: body.Format, ReplyTo: body.ReplyTo}, actorName(caller))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messageId": result.MessageID})
}

// ReloadChannels handles POST /api/v1/im/channels/reload: it re-reads the
// startup config file/env and upserts its channels.
func (h *Handler) ReloadChannels(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	count, err := h.svc.Reload(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	h.svc.recordAudit(r.Context(), audit.Event{
		Who:    actorName(caller),
		Role:   "admin",
		Target: "im",
		Action: "im_channels_reload",
		Detail: fmt.Sprintf("channels=%d", count),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": count})
}

// HealthOverview handles GET /api/v1/im/health.
func (h *Handler) HealthOverview(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	overview, err := h.svc.HealthOverview(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

// Callback handles GET/POST /api/v1/im/webhook/{id}. Authentication is the
// platform signature verified by the platform connector, not controller auth.
func (h *Handler) Callback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, Errorf(http.StatusMethodNotAllowed, "仅支持 GET 和 POST"))
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxMessageBodyLen+1))
		if err != nil {
			writeError(w, Errorf(http.StatusBadRequest, "读取回调请求失败"))
			return
		}
		if len(body) > maxMessageBodyLen {
			writeError(w, Errorf(http.StatusRequestEntityTooLarge, "回调请求体过大"))
			return
		}
	}
	result, err := h.svc.HandleCallback(r.Context(), r.PathValue("id"), CallbackRequest{
		Method: r.Method,
		Query:  r.URL.Query(),
		Header: r.Header.Clone(),
		Body:   body,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	status := result.Status
	if status == 0 {
		status = http.StatusOK
	}
	if result.ContentType != "" {
		w.Header().Set("Content-Type", result.ContentType)
	}
	w.WriteHeader(status)
	_, _ = w.Write(result.Body)
}
