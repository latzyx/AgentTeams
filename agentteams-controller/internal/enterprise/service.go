// Package enterprise adds opt-in organization, session and release APIs to
// the existing Controller. Human CRs remain the authority for permissions.
package enterprise

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/enterprise/wecom"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const Base = "/api/v1/enterprise"
const SessionPrefix = "ates_"

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)

type DirectoryProvider interface {
	Issuer() string
	LoginURL(redirect, state string, inApp bool) string
	Authenticate(context.Context, string) (wecom.Member, error)
	Directory(context.Context) (wecom.Directory, error)
}

type Config struct {
	Origin       string
	Directory    DirectoryProvider
	SyncInterval time.Duration
	SessionTTL   time.Duration
	Targets      map[string]Target
}

// Target is supplied by the deployment operator, never by an invocation.
// Endpoints expose only the target name. Token is not a client credential.
type Target struct {
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	Model     string `json:"model,omitempty"`
	Token     string `json:"token"`
	HealthURL string `json:"healthUrl,omitempty"`
	image     string
	client    *http.Client
}

func ConfigFromEnv() (*Config, error) {
	enabled := os.Getenv("AGENTTEAMS_ENTERPRISE_ENABLED")
	if enabled == "" || enabled == "false" || enabled == "0" {
		return nil, nil
	}
	if enabled != "true" && enabled != "1" {
		return nil, errors.New("invalid AGENTTEAMS_ENTERPRISE_ENABLED")
	}
	c := &Config{Origin: strings.TrimSuffix(os.Getenv("AGENTTEAMS_ENTERPRISE_ORIGIN"), "/"), SessionTTL: 8 * time.Hour}
	u, err := url.Parse(c.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || c.Origin != "https://"+u.Host {
		return nil, errors.New("AGENTTEAMS_ENTERPRISE_ORIGIN must be an HTTPS origin without a path")
	}
	if raw := os.Getenv("AGENTTEAMS_ENTERPRISE_SESSION_TTL"); raw != "" {
		c.SessionTTL, err = time.ParseDuration(raw)
		if err != nil || c.SessionTTL < 5*time.Minute || c.SessionTTL > 7*24*time.Hour {
			return nil, errors.New("enterprise session TTL must be between 5m and 168h")
		}
	}
	if raw := os.Getenv("AGENTTEAMS_WECOM_SYNC_INTERVAL"); raw != "" {
		c.SyncInterval, err = time.ParseDuration(raw)
		if err != nil || (c.SyncInterval != 0 && c.SyncInterval < 5*time.Minute) {
			return nil, errors.New("WeCom sync interval must be zero or at least 5m")
		}
	}
	id, agent, secret := os.Getenv("AGENTTEAMS_WECOM_CORP_ID"), os.Getenv("AGENTTEAMS_WECOM_AGENT_ID"), os.Getenv("AGENTTEAMS_WECOM_SECRET")
	if id != "" || agent != "" || secret != "" || c.SyncInterval != 0 {
		provider, err := wecom.New(id, agent, secret)
		if err != nil {
			return nil, err
		}
		c.Directory = provider
	}
	if raw := os.Getenv("AGENTTEAMS_ENTERPRISE_TARGETS"); raw != "" {
		if strictJSON(strings.NewReader(raw), &c.Targets) != nil || c.Targets == nil {
			return nil, errors.New("invalid AGENTTEAMS_ENTERPRISE_TARGETS")
		}
		for name, t := range c.Targets {
			if !namePattern.MatchString(name) || !t.valid() {
				return nil, errors.New("invalid enterprise upstream declaration, check alias, kind, HTTPS URL, model and token")
			}
		}
	}
	if raw := os.Getenv("AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS"); raw != "" {
		if err := c.addManagedAgents(raw); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (t Target) valid() bool {
	u, err := url.Parse(t.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(t.Token) == "" || strings.ContainsAny(t.Token, "\r\n") {
		return false
	}
	if t.HealthURL != "" {
		health, err := url.Parse(t.HealthURL)
		if err != nil || health.Scheme != u.Scheme || health.Host != u.Host || health.User != nil || health.RawQuery != "" || health.Fragment != "" {
			return false
		}
	}
	return (t.Kind == "remote" && strings.TrimSpace(t.Model) != "" && len(t.Model) <= 256) || (t.Kind == "mcp" && t.Model == "" && t.HealthURL == "")
}

type Dependencies struct {
	Client                            client.Client
	Reader                            client.Reader
	Namespace, Controller, GatewayURL string
	MatrixURL                         string
	UnifiedEntry                      bool
	Audit                             *audit.Client
	WorkerKey                         func(context.Context, string) (string, error)
	MatrixToken                       func(context.Context, *v1.Human) (string, error)
	MCPRequest                        func(ctx context.Context, target Target, method string, params map[string]any) (map[string]any, error)
	WorkerReady                       func(ctx context.Context, worker, domain string) error
}

type Service struct {
	Config
	Dependencies
	http      *http.Client
	syncMu    sync.Mutex
	trafficMu sync.Mutex
	inFlight  map[string]int
	now       func() time.Time
}

func New(cfg Config, d Dependencies) *Service {
	if d.Reader == nil {
		d.Reader = d.Client
	}
	if d.Audit == nil {
		d.Audit = audit.NewClient(nil)
	}
	if cfg.SessionTTL == 0 {
		cfg.SessionTTL = 8 * time.Hour
	}
	return &Service{Config: cfg, Dependencies: d, inFlight: make(map[string]int), now: func() time.Time { return time.Now().UTC() },
		http: upstreamClient(nil)}
}

func (s *Service) owns(obj client.Object) bool {
	return obj.GetNamespace() == s.Namespace && (s.Controller == "" || obj.GetLabels()[v1.LabelController] == s.Controller)
}

func (s *Service) labels() map[string]string {
	labels := map[string]string{}
	if s.Controller != "" {
		labels[v1.LabelController] = s.Controller
	}
	return labels
}

func (s *Service) scope() []client.ListOption {
	return []client.ListOption{client.InNamespace(s.Namespace), client.MatchingLabels(s.labels())}
}

func (s *Service) audit(ctx context.Context, action, target, detail string) {
	who, role := "controller", "system"
	if c := auth.CallerFromContext(ctx); c != nil {
		who = c.Username
		role = c.Role
	}
	s.record(ctx, who, role, action, target, detail)
}
func (s *Service) record(ctx context.Context, who, role, action, target, detail string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.Audit.Record(ctx, audit.Event{Who: who, Role: role, Action: action, Target: target, Detail: detail})
}

func randomID() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic("invalid enterprise digest input")
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func strictJSON(reader io.Reader, v any) error {
	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

func input(w http.ResponseWriter, r *http.Request, v any) bool {
	if strictJSON(http.MaxBytesReader(w, r.Body, 128<<10), v) != nil {
		fail(w, 400, "请求体格式不正确或超过 128 KiB")
		return false
	}
	return true
}

func fail(w http.ResponseWriter, code int, msg string) { httputil.WriteError(w, code, msg) }
func send(w http.ResponseWriter, v any)                { httputil.WriteJSON(w, 200, v) }

func admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := auth.CallerFromContext(r.Context())
		if c == nil || c.Role != auth.RoleAdmin {
			fail(w, 403, "仅系统管理员可以管理企业设置")
			return
		}
		next(w, r)
	}
}

func (s *Service) limited(timeout time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Register also returns the middleware used by the rest of the Controller
// so an explicitly issued enterprise bearer token can use the normal APIs.
func (s *Service) Register(mux *http.ServeMux, mw *auth.Middleware) *auth.Middleware {
	// Endpoint keys are only accepted on the explicit invocation route.
	// Reject misplaced keys locally, before TokenReview or Matrix whoami.
	mw = mw.WithTokenPrefix(SessionPrefix, s).WithTokenPrefix(keyPrefix, s)
	handle := func(method, path string, h http.Handler, timeout time.Duration) {
		mux.Handle(method+" "+Base+path, s.limited(timeout, h))
	}
	private := func(method, path string, h http.HandlerFunc, timeout time.Duration) {
		handle(method, path, mw.Authenticate(h), timeout)
	}
	manage := func(method, path string, h http.HandlerFunc) {
		private(method, path, admin(h), 30*time.Second)
	}
	handle("GET", "/options", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		send(w, map[string]bool{"wecom": s.Directory != nil})
	}), 10*time.Second)
	handle("GET", "/wecom/login", http.HandlerFunc(s.login), 10*time.Second)
	handle("GET", "/wecom/callback", http.HandlerFunc(s.callback), 30*time.Second)
	handle("POST", "/wecom/exchange", http.HandlerFunc(s.exchange), 10*time.Second)
	s.registerMatrix(mux)
	private("GET", "/me", s.me, 10*time.Second)
	private("POST", "/logout", s.logout, 10*time.Second)
	private("POST", "/session/token", s.issueToken, 10*time.Second)
	manage("GET", "/sessions", s.sessions)
	manage("DELETE", "/sessions/{id}", s.revokeSession)
	manage("GET", "/organization", s.organization)
	private("POST", "/organization/preview", admin(s.syncDirectory), 3*time.Minute)
	private("POST", "/organization/sync", admin(s.syncDirectory), 5*time.Minute)
	manage("GET", "/resources", s.resources)
	private("GET", "/endpoints", s.endpoints, 30*time.Second)
	manage("POST", "/endpoints/{name}", s.changeEndpoint)
	handle("POST", "/endpoints/{name}/v1/chat/completions", s.invocation(mw), 305*time.Second)
	manage("GET", "/mcp", s.policies)
	manage("GET", "/mcp/{server}/tools", s.discover)
	manage("PUT", "/mcp/{server}/{worker}", s.setPolicy)
	handle("POST", "/mcp/{server}/{worker}", http.HandlerFunc(s.callTool), 35*time.Second)
	return mw
}

// Run is owned by the elected Controller. Independent HTTP requests do not
// start background loops, and no sync is attempted until explicitly enabled.
func (s *Service) Run(ctx context.Context) error {
	cleanup := time.NewTicker(10 * time.Minute)
	defer cleanup.Stop()
	var syncC <-chan time.Time
	if s.SyncInterval > 0 && s.Directory != nil {
		t := time.NewTicker(s.SyncInterval)
		defer t.Stop()
		syncC = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-cleanup.C:
			child, cancel := context.WithTimeout(ctx, 60*time.Second)
			err := s.purgeSessions(child)
			cancel()
			if err != nil {
				log.FromContext(ctx).Error(err, "enterprise session cleanup failed")
			}
		case <-syncC:
			child, cancel := context.WithTimeout(ctx, 5*time.Minute)
			err := s.automaticSync(child)
			cancel()
			if err != nil {
				log.FromContext(ctx).Error(err, "WeCom sync requires attention")
				s.audit(ctx, "organization_sync_blocked", "wecom", "manual review required")
			}
		}
	}
}

func (s *Service) resources(w http.ResponseWriter, r *http.Request) {
	var teams v1.TeamList
	var workers v1.WorkerList
	ctx := r.Context()
	if s.Reader.List(ctx, &teams, s.scope()...) != nil || s.Reader.List(ctx, &workers, s.scope()...) != nil {
		fail(w, 503, "暂时无法读取资源")
		return
	}
	names := []string{}
	agents := []map[string]any{}
	targets := map[string]string{}
	for _, team := range teams.Items {
		if team.DeletionTimestamp.IsZero() {
			names = append(names, team.Name)
		}
	}
	for _, worker := range workers.Items {
		if worker.DeletionTimestamp.IsZero() {
			agents = append(agents, map[string]any{"name": worker.Name, "phase": worker.Status.Phase, "published": worker.Annotations[v1.WorkerAPIDomain] != ""})
		}
	}
	for name, t := range s.Targets {
		targets[name] = t.Kind
		if t.image != "" {
			targets[name] = "managed"
		}
	}
	send(w, map[string]any{"teams": names, "workers": agents, "targets": targets, "wecom": s.Directory != nil, "syncIntervalSeconds": int64(s.SyncInterval.Seconds())})
}

func memberDepartment(h *v1.Human) int64 {
	id, _ := strconv.ParseInt(h.Annotations[departmentKey], 10, 64)
	return id
}

func (s *Service) getWorker(ctx context.Context, name string) (*v1.Worker, error) {
	var worker v1.Worker
	if name == "" || s.Reader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &worker) != nil || !s.owns(&worker) || !worker.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("Worker %s 不存在或无权访问", name)
	}
	return &worker, nil
}
