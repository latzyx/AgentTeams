package enterprise

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/quota"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type humanLookup = v1beta1.Human

// Error carries an HTTP status and user-facing message.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func errorf(status int, format string, args ...any) error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// RoleEndpointKey marks a caller authenticated by an Endpoint invocation key.
const RoleEndpointKey = authpkg.RoleEndpointKey

const (
	sessionTTL         = 12 * time.Hour
	apiTokenTTL        = 30 * time.Minute
	ticketTTL          = 5 * time.Minute
	loginStateTTL      = 10 * time.Minute
	ticketCookieMaxAge = int(ticketTTL / time.Second)
)

// Session is one enterprise Login session (browser) or derived API token.
type Session struct {
	ID              string
	Kind            string // browser | api
	Token           string
	ParentID        string
	UserName        string // Human CR name
	DisplayName     string
	MatrixUserID    string
	PermissionLevel int
	Teams           []string
	Workers         []string
	Issued          time.Time
	Expires         time.Time
	MatrixToken     string
	// HumanBound marks sessions tied to a Human CR (WeCom browser sessions and
	// the API tokens derived from them). Authentication re-reads the Human CR
	// and fails when it has been removed (offboarding/suspension).
	HumanBound bool
}

type loginTicket struct {
	UserName        string
	DisplayName     string
	MatrixUserID    string
	PermissionLevel int
	Teams           []string
	Workers         []string
	Expires         time.Time
}

// Service implements the enterprise capability layer: identity/org sync,
// sessions, endpoint releases, MCP tool grants, cloud VPC/remote/managed
// targets and autoscaling policy.
type Service struct {
	cfg            Config
	store          Store
	client         client.Client
	namespace      string
	controllerName string
	dir            Directory

	// OSS reads the shared MCP registry so tool discovery and resource
	// listings match the rest of the deployment.
	OSS oss.StorageClient

	// Quota enforces unified quota policies on Endpoint concurrency and
	// invocation metering (nil when AGENTTEAMS_QUOTA_ENABLED is off).
	Quota *quota.Service

	// Audit records enterprise administrative mutations through the shared
	// audit trail when configured.
	Audit *audit.Client

	httpClient *http.Client

	// activeRequests counts in-flight chat-completions requests admitted by the
	// endpoint concurrency gates.
	activeRequests atomic.Int64

	// MatrixToken optionally obtains a Matrix access token for a Human so the
	// enterprise /matrix proxy can forward Matrix CS API calls. nil in mock
	// deployments (the proxy then answers an empty, offline mock state).
	MatrixToken func(ctx context.Context, username string) (string, error)

	// WorkerEndpoint resolves the chat-completions URL of a managed Worker.
	// nil disables live worker forwarding. Kept as a convenience for local
	// adapters; deployments should inject WorkerInvoker.
	WorkerEndpoint func(ctx context.Context, name string) (string, error)

	// WorkerInvoker is the adapter that forwards chat-completions to a
	// published Worker. When nil a default HTTP adapter built from
	// WorkerEndpoint, Secrets and httpClient is used.
	WorkerInvoker WorkerInvoker

	// Secrets stores write-only material (endpoint Worker invocation keys)
	// outside the enterprise state document.
	Secrets SecretStore

	// DeactivateHuman is invoked when directory sync removes (offboards) a
	// member; the app wires it to the identity source's EnsureDeactivated
	// so the Matrix account is disabled and its tokens revoked.
	DeactivateHuman func(ctx context.Context, humanName string) error

	// Cloud is the cloud-provider adapter (see CloudProvider).
	Cloud CloudProvider

	// SessionStore optionally persists sessions/tickets/login states in shared
	// storage so multiple controller replicas share one login state. When nil
	// the in-memory maps below are used.
	SessionStore SessionStore

	// WorkerCounter reports the current Worker replica count for /autoscale.
	// NewService installs the Kubernetes cluster counter when a client is
	// available and the deterministic local counter otherwise; deployments
	// may override it.
	WorkerCounter WorkerCounter

	// AutoscaleExecutor applies desired replica counts to Worker lifecycle.
	// NewService installs the Kubernetes Worker executor when a client is
	// available; deployments may override it.
	AutoscaleExecutor AutoscaleExecutor

	mu            sync.Mutex // guards in-memory sessions, tickets and login states
	stateMu       sync.Mutex // serializes state load/modify/save operations
	semMu         sync.Mutex // guards per-endpoint concurrency gates
	semMap        map[string]int
	stateCacheMu  sync.RWMutex
	stateCache    *State
	stateCacheGen uint64
	sessions      map[string]*Session // token -> session
	byID          map[string]*Session // id -> session
	tickets       map[string]*loginTicket
	loginStates   map[string]time.Time
}

// NewService constructs the enterprise service.
func NewService(cfg Config, store Store, k8s client.Client, namespace, controllerName string) *Service {
	if store == nil {
		store = NewMemoryStore()
	}
	var counter WorkerCounter = localWorkerCounter{}
	var executor AutoscaleExecutor
	if k8s != nil {
		counter = clusterWorkerCounter{client: k8s, namespace: namespace}
		executor = k8sAutoscaleExecutor{client: k8s, namespace: namespace}
	}
	return &Service{
		cfg:               cfg,
		store:             store,
		client:            k8s,
		namespace:         namespace,
		controllerName:    controllerName,
		dir:               NewDirectory(cfg),
		httpClient:        &http.Client{Timeout: 60 * time.Second},
		Secrets:           NewMemorySecretStore(),
		Cloud:             mockCloudProvider{},
		WorkerCounter:     counter,
		AutoscaleExecutor: executor,
		semMap:            map[string]int{},
		sessions:          map[string]*Session{},
		byID:              map[string]*Session{},
		tickets:           map[string]*loginTicket{},
		loginStates:       map[string]time.Time{},
	}
}

// ---------- State cache ----------

// cachedState checks the authoritative store version on every read, so an
// endpoint key/policy revoked by another controller cannot remain usable for a
// local TTL window. Versioned stores avoid downloading unchanged documents;
// other implementations must read fresh. Cache write generations prevent an
// overlapping miss from republishing a superseded local snapshot.
func (s *Service) cachedState(ctx context.Context) (*State, error) {
	versioned, ok := s.store.(versionedStore)
	if !ok {
		return s.store.Load(ctx)
	}
	version, err := versioned.Version(ctx)
	if err != nil {
		return nil, err
	}
	s.stateCacheMu.RLock()
	gen := s.stateCacheGen
	if s.stateCache != nil && s.stateCache.etag == version {
		st := s.stateCache
		s.stateCacheMu.RUnlock()
		return st, nil
	}
	s.stateCacheMu.RUnlock()
	st, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	s.stateCacheMu.Lock()
	if gen == s.stateCacheGen {
		s.stateCache = cloneState(st)
		s.stateCacheGen++
	}
	s.stateCacheMu.Unlock()
	return st, nil
}

// updateStateCache publishes only a body bound to its own store version.
func (s *Service) updateStateCache(state *State) {
	var cp *State
	if state != nil && (!state.persisted || state.etag != "") {
		cp = cloneState(state)
	}
	s.stateCacheMu.Lock()
	s.stateCache = cp
	s.stateCacheGen++
	s.stateCacheMu.Unlock()
}

func (s *Service) saveState(ctx context.Context, state *State) error {
	if err := s.store.Save(ctx, state); err != nil {
		return err
	}
	s.updateStateCache(state)
	return nil
}

func cloneState(state *State) *State {
	if state == nil {
		return nil
	}
	out := newState()
	raw, err := json.Marshal(state)
	if err != nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil
	}
	out.ensure()
	out.etag = state.etag
	out.persisted = state.persisted
	return out
}

func (s *Service) Config() Config { return s.cfg }

// WeComEnabled reports whether the enterprise WeCom login is configured.
func (s *Service) WeComEnabled() bool { return s.cfg.WeComEnabled && s.dir != nil }

func randomString(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("enterprise: crypto/rand failed: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewSecretToken returns a random secret with the given prefix; 32 random
// bytes encode to the 43-character body the dashboard validates.
func NewSecretToken(prefix string) string { return prefix + randomString(32) }

func randomHexID(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("enterprise: crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ---------- Sessions ----------

func (s *Service) issueSessionLocked(sess *Session) *Session {
	now := time.Now()
	sess.Issued = now
	s.sessions[sess.Token] = sess
	s.byID[sess.ID] = sess
	return sess
}

func (s *Service) cleanupLocked(now time.Time) {
	for token, sess := range s.sessions {
		if !now.Before(sess.Expires) {
			delete(s.sessions, token)
			delete(s.byID, sess.ID)
		}
	}
	for id, sess := range s.byID {
		if !now.Before(sess.Expires) {
			delete(s.byID, id)
			delete(s.sessions, sess.Token)
		}
	}
	for ticket, t := range s.tickets {
		if !now.Before(t.Expires) {
			delete(s.tickets, ticket)
		}
	}
	for state, exp := range s.loginStates {
		if !now.Before(exp) {
			delete(s.loginStates, state)
		}
	}
}

func (s *Service) createBrowserSession(ctx context.Context, userName, displayName, matrixUserID string, level int, teams, workers []string, matrixToken string) (*Session, error) {
	now := time.Now()
	session := &Session{
		ID:              randomHexID(16),
		Kind:            "browser",
		Token:           NewSecretToken("ates_"),
		UserName:        userName,
		DisplayName:     displayName,
		MatrixUserID:    matrixUserID,
		PermissionLevel: level,
		Teams:           append([]string(nil), teams...),
		Workers:         append([]string(nil), workers...),
		Issued:          now,
		Expires:         now.Add(sessionTTL),
		MatrixToken:     matrixToken,
		HumanBound:      true,
	}
	if s.SessionStore != nil {
		err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			doc.cleanup(now)
			doc.Sessions = append(doc.Sessions, session)
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		return session, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(now)
	return s.issueSessionLocked(session), nil
}

func (s *Service) sessionByToken(token string) *Session {
	return s.sessionByTokenContext(context.Background(), token)
}

func (s *Service) sessionByTokenContext(ctx context.Context, token string) *Session {
	if !strings.HasPrefix(token, "ates_") {
		return nil
	}
	now := time.Now()
	if s.SessionStore != nil {
		doc, err := s.loadSessionDoc(ctx)
		if err != nil {
			return nil
		}
		sess := doc.byToken(token)
		if sess == nil || !now.Before(sess.Expires) {
			return nil
		}
		cp := *sess
		return &cp
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[token]
	if sess == nil || !now.Before(sess.Expires) {
		return nil
	}
	cp := *sess
	return &cp
}

// IssueAPIToken creates a short-lived token scoped to the caller's identity.
func (s *Service) IssueAPIToken(caller *authpkg.CallerIdentity, rawToken string) (*Session, error) {
	return s.IssueAPITokenContext(context.Background(), caller, rawToken)
}

// IssueAPITokenContext creates a short-lived token scoped to the caller's
// identity, using ctx for the optional Human CR binding lookup.
func (s *Service) IssueAPITokenContext(ctx context.Context, caller *authpkg.CallerIdentity, rawToken string) (*Session, error) {
	if caller == nil {
		return nil, errors.New("authentication required")
	}
	now := time.Now()
	expires := now.Add(apiTokenTTL)
	parentID := ""
	displayName := caller.Username
	matrixUserID := caller.MatrixUserID
	teams := append([]string(nil), caller.Teams...)
	workers := append([]string(nil), caller.AccessibleWorkers...)
	level := caller.HumanPermissionLevel
	if caller.Role == authpkg.RoleAdmin {
		// Controller/TokenReview admin identities carry no Human permission
		// level; keep the derived token an administrator.
		level = 1
	}
	humanBound := false
	parent := s.sessionByTokenContext(ctx, rawToken)
	if strings.HasPrefix(rawToken, "ates_") && parent == nil {
		return nil, errorf(http.StatusUnauthorized, "父会话已失效")
	}
	if parent != nil {
		if parent.UserName != caller.Username {
			return nil, errorf(http.StatusForbidden, "会话身份不匹配")
		}
		parentID = parent.ID
		displayName = parent.DisplayName
		matrixUserID = parent.MatrixUserID
		humanBound = parent.HumanBound
		if parent.Expires.Before(expires) {
			expires = parent.Expires
		}
	} else {
		humanBound = s.callerHumanBound(ctx, caller)
	}
	if matrixUserID == "" {
		matrixUserID = "@" + caller.Username + ":" + s.cfg.MatrixDomain
	}
	session := &Session{
		ID:              randomHexID(16),
		Kind:            "api",
		Token:           NewSecretToken("ates_"),
		ParentID:        parentID,
		UserName:        caller.Username,
		DisplayName:     displayName,
		MatrixUserID:    matrixUserID,
		PermissionLevel: level,
		Teams:           teams,
		Workers:         workers,
		Issued:          now,
		Expires:         expires,
		HumanBound:      humanBound,
	}
	if s.SessionStore != nil {
		if err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			doc.cleanup(time.Now())
			// A CAS retry after revocation must never mint an independent
			// token. Validate the parent against the exact document we mutate.
			if parentID != "" {
				current := doc.byToken(rawToken)
				if current == nil || current.ID != parentID || !time.Now().Before(current.Expires) {
					return false, errorf(http.StatusUnauthorized, "父会话已失效")
				}
			}
			if !time.Now().Before(session.Expires) {
				return false, errorf(http.StatusUnauthorized, "会话已失效")
			}
			doc.Sessions = append(doc.Sessions, session)
			return true, nil
		}); err != nil {
			return nil, err
		}
		return session, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	if parentID != "" {
		current := s.sessions[rawToken]
		if current == nil || current.ID != parentID || !time.Now().Before(current.Expires) {
			return nil, errorf(http.StatusUnauthorized, "父会话已失效")
		}
	}
	if !time.Now().Before(session.Expires) {
		return nil, errorf(http.StatusUnauthorized, "会话已失效")
	}
	s.issueSessionLocked(session)
	return session, nil
}

// callerHumanBound reports whether an identity obtained without an existing
// enterprise session is backed by a Human CR. RoleHuman identities always
// originate from a Human CR. An administrator identity may come either from a
// Matrix L1 Human CR or from a static/service-account authenticator; only the
// former must be re-checked against the Human CR on each request, otherwise
// derived tokens for local/static administrators would fail immediately.
func (s *Service) callerHumanBound(ctx context.Context, caller *authpkg.CallerIdentity) bool {
	if caller.Role == authpkg.RoleHuman {
		return true
	}
	if caller.Role != authpkg.RoleAdmin || caller.HumanPermissionLevel != 1 || s.client == nil || caller.Username == "" {
		return false
	}
	var human humanLookup
	return s.client.Get(ctx, client.ObjectKey{Name: caller.Username, Namespace: s.namespace}, &human) == nil
}

// ListSessions returns all active sessions.
func (s *Service) ListSessions() []SessionView {
	views, _ := s.ListSessionsContext(context.Background())
	return views
}

// ListSessionsContext preserves storage failures for HTTP and autoscaling.
func (s *Service) ListSessionsContext(ctx context.Context) ([]SessionView, error) {
	now := time.Now()
	var views []SessionView
	if s.SessionStore != nil {
		doc, err := s.loadSessionDoc(ctx)
		if err != nil {
			return nil, errorf(http.StatusServiceUnavailable, "会话存储不可读：%v", err)
		}
		for _, sess := range doc.Sessions {
			if sess == nil || !now.Before(sess.Expires) {
				continue
			}
			views = append(views, sessionViewOf(sess))
		}
		sortSessionViewsSort(views)
		return views, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(now)
	out := make([]SessionView, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, sessionViewOf(sess))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Issued != out[j].Issued {
			return out[i].Issued > out[j].Issued
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func sessionViewOf(sess *Session) SessionView {
	return SessionView{
		ID:          sess.ID,
		Kind:        sess.Kind,
		DisplayName: sess.DisplayName,
		UserID:      sess.MatrixUserID,
		Issued:      sess.Issued.UTC().Format(time.RFC3339),
		Expires:     sess.Expires.UTC().Format(time.RFC3339),
	}
}

// sortSessionViews orders session views newest-first by issued time, then ID.
func sortSessionViewsSort(out []SessionView) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Issued != out[j].Issued {
			return out[i].Issued > out[j].Issued
		}
		return out[i].ID < out[j].ID
	})
}

// RevokeSession removes a session and any API tokens derived from it
// (transitively across chained derivations).
func (s *Service) RevokeSession(id string) bool {
	revoked, _ := s.RevokeSessionContext(context.Background(), id)
	return revoked
}

func (s *Service) RevokeSessionContext(ctx context.Context, id string) (bool, error) {
	if s.SessionStore != nil {
		revoked := false
		err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			doc.cleanup(now)
			found := false
			for _, sess := range doc.Sessions {
				if sess != nil && sess.ID == id {
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
			doc.removeSessions(doc.descendants(map[string]bool{id: true}))
			revoked = true
			return true, nil
		})
		if err != nil {
			return false, errorf(http.StatusServiceUnavailable, "撤销会话存储不可用：%v", err)
		}
		return revoked, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	return s.revokeSessionLocked(id), nil
}

// revokeSessionLocked removes id and every session whose ParentID chain
// leads back to it. Caller holds s.mu.
func (s *Service) revokeSessionLocked(id string) bool {
	if s.byID[id] == nil {
		return false
	}
	removed := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, candidate := range s.sessions {
			if candidate.ParentID != "" && removed[candidate.ParentID] && !removed[candidate.ID] {
				removed[candidate.ID] = true
				changed = true
			}
		}
	}
	for token, candidate := range s.sessions {
		if removed[candidate.ID] {
			delete(s.sessions, token)
			delete(s.byID, candidate.ID)
		}
	}
	return true
}

// Logout revokes the enterprise session that owns rawToken.
func (s *Service) Logout(rawToken string) bool {
	revoked, _ := s.LogoutContext(context.Background(), rawToken)
	return revoked
}

func (s *Service) LogoutContext(ctx context.Context, rawToken string) (bool, error) {
	if !strings.HasPrefix(rawToken, "ates_") {
		return false, nil
	}
	if s.SessionStore != nil {
		revoked := false
		err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			doc.cleanup(now)
			sess := doc.byToken(rawToken)
			if sess == nil {
				return false, nil
			}
			doc.removeSessions(doc.descendants(map[string]bool{sess.ID: true}))
			revoked = true
			return true, nil
		})
		if err != nil {
			return false, errorf(http.StatusServiceUnavailable, "注销会话存储不可用：%v", err)
		}
		return revoked, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	sess := s.sessions[rawToken]
	if sess == nil {
		return false, nil
	}
	return s.revokeSessionLocked(sess.ID), nil
}

// ---------- Authentication ----------

// Authenticate implements auth.Authenticator for enterprise session tokens
// (ates_) and Endpoint invocation keys (atk_).
func (s *Service) Authenticate(ctx context.Context, token string) (*authpkg.CallerIdentity, error) {
	if strings.HasPrefix(token, "atk_") {
		return s.authenticateEndpointKey(ctx, token)
	}
	if !strings.HasPrefix(token, "ates_") {
		return nil, fmt.Errorf("%w: not an enterprise token", authpkg.ErrNotApplicable)
	}
	sess := s.sessionByTokenContext(ctx, token)
	if sess == nil {
		return nil, errors.New("enterprise session expired or revoked")
	}
	return s.identityForSession(ctx, sess)
}

func (s *Service) authenticateEndpointKey(ctx context.Context, token string) (*authpkg.CallerIdentity, error) {
	state, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	hash := hashToken(token)
	now := time.Now()
	for name, ep := range state.Endpoints {
		if ep == nil {
			continue
		}
		for _, key := range ep.Keys {
			if subtle.ConstantTimeCompare([]byte(key.Hash), []byte(hash)) != 1 {
				continue
			}
			if exp, err := time.Parse(time.RFC3339, key.Expires); err != nil || !now.Before(exp) {
				return nil, errors.New("endpoint key expired")
			}
			return &authpkg.CallerIdentity{Role: RoleEndpointKey, Username: key.ID, EndpointName: name}, nil
		}
	}
	return nil, errors.New("invalid endpoint key")
}

// identityForSession resolves the caller identity, preferring the current
// Human CR so permission changes and offboarding apply to existing sessions
// immediately. Sessions bound to a Human CR are rejected once that CR is gone.
func (s *Service) identityForSession(ctx context.Context, sess *Session) (*authpkg.CallerIdentity, error) {
	level := sess.PermissionLevel
	teams := append([]string(nil), sess.Teams...)
	workers := append([]string(nil), sess.Workers...)
	if s.client != nil && sess.UserName != "" && sess.HumanBound {
		var human humanLookup
		if err := s.client.Get(ctx, client.ObjectKey{Name: sess.UserName, Namespace: s.namespace}, &human); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, errors.New("企业账号已停用或移除")
			}
			return nil, err
		}
		level = human.Spec.PermissionLevel
		teams = append([]string(nil), human.Spec.AccessibleTeams...)
		workers = append([]string(nil), human.Spec.AccessibleWorkers...)
	}
	matrixUserID := sess.MatrixUserID
	if matrixUserID == "" {
		matrixUserID = "@" + sess.UserName + ":" + s.cfg.MatrixDomain
	}
	switch level {
	case 1:
		return &authpkg.CallerIdentity{
			Role:                 authpkg.RoleAdmin,
			Username:             sess.UserName,
			MatrixUserID:         matrixUserID,
			HumanPermissionLevel: 1,
		}, nil
	case 2:
		return &authpkg.CallerIdentity{
			Role:                 authpkg.RoleHuman,
			Username:             sess.UserName,
			MatrixUserID:         matrixUserID,
			HumanPermissionLevel: 2,
			Teams:                teams,
		}, nil
	default:
		return &authpkg.CallerIdentity{
			Role:                 authpkg.RoleHuman,
			Username:             sess.UserName,
			MatrixUserID:         matrixUserID,
			HumanPermissionLevel: 3,
			AccessibleWorkers:    workers,
		}, nil
	}
}

// revokeSessionsForUser removes every session (browser and derived API
// tokens) owned by the given Human CR name.
func (s *Service) revokeSessionsForUser(ctx context.Context, userName string) error {
	if userName == "" {
		return nil
	}
	if s.SessionStore != nil {
		return s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			doc.cleanup(time.Now())
			seed := map[string]bool{}
			for _, sess := range doc.Sessions {
				if sess != nil && sess.UserName == userName {
					seed[sess.ID] = true
				}
			}
			if len(seed) == 0 {
				return false, nil
			}
			doc.removeSessions(doc.descendants(seed))
			return true, nil
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	removed := map[string]bool{}
	for _, sess := range s.sessions {
		if sess.UserName == userName {
			removed[sess.ID] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, sess := range s.sessions {
			if sess.ParentID != "" && removed[sess.ParentID] && !removed[sess.ID] {
				removed[sess.ID] = true
				changed = true
			}
		}
	}
	for token, sess := range s.sessions {
		if removed[sess.ID] {
			delete(s.sessions, token)
			delete(s.byID, sess.ID)
		}
	}
	return nil
}

// MatrixSession resolves a live enterprise session for the Matrix proxy and
// re-checks its Human binding, so offboarded or removed members lose proxy
// access immediately just like Authenticate.
func (s *Service) MatrixSession(ctx context.Context, token string) (*Session, error) {
	sess := s.sessionByTokenContext(ctx, token)
	if sess == nil {
		return nil, errors.New("企业会话无效或已失效")
	}
	if _, err := s.identityForSession(ctx, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// ---------- WeCom login ----------

// StartLogin records a login state and returns the IdP authorize URL.
func (s *Service) StartLogin(redirectURI string) (string, error) {
	if !s.WeComEnabled() {
		return "", errors.New("wecom login is not configured")
	}
	state := randomString(16)
	if s.SessionStore != nil {
		ctx := context.Background()
		if err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			doc.cleanup(now)
			doc.LoginStates[state] = now.Add(loginStateTTL)
			return true, nil
		}); err != nil {
			return "", err
		}
		return s.dir.AuthorizeURL(state, redirectURI), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	s.loginStates[state] = time.Now().Add(loginStateTTL)
	return s.dir.AuthorizeURL(state, redirectURI), nil
}

// ConsumeLoginState validates and removes a login state.
func (s *Service) ConsumeLoginState(state string) bool {
	if s.SessionStore != nil {
		valid := false
		err := s.mutateSessionDoc(context.Background(), func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			exp, ok := doc.LoginStates[state]
			if !ok {
				return false, nil
			}
			delete(doc.LoginStates, state)
			valid = now.Before(exp)
			return true, nil
		})
		if err != nil {
			return false
		}
		return valid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.loginStates[state]
	if !ok || !time.Now().Before(exp) {
		delete(s.loginStates, state)
		return false
	}
	delete(s.loginStates, state)
	return true
}

// ValidLoginState reports whether state is a live pending login state without
// consuming it.
func (s *Service) ValidLoginState(state string) bool {
	if s.SessionStore != nil {
		doc, err := s.loadSessionDoc(context.Background())
		if err != nil {
			return false
		}
		exp, ok := doc.LoginStates[state]
		return ok && time.Now().Before(exp)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.loginStates[state]
	return ok && time.Now().Before(exp)
}

// FailRedirect is the dashboard URL for a failed WeCom login.
func (s *Service) FailRedirect() string {
	return s.cfg.DashboardBase + "/?reason=wecom"
}

// SuccessRedirect is the dashboard callback URL that receives the ticket cookie.
func (s *Service) SuccessRedirect() string {
	return s.cfg.DashboardBase + "/api/auth/wecom"
}

// CompleteLogin resolves the auth code, matches it to a synced member and
// creates a one-use ticket.
func (s *Service) CompleteLogin(ctx context.Context, code string) (string, error) {
	if !s.WeComEnabled() {
		return "", errors.New("wecom login is not configured")
	}
	identity, err := s.dir.ResolveCode(ctx, code)
	if err != nil {
		return "", err
	}
	state, err := s.cachedState(ctx)
	if err != nil {
		return "", err
	}
	var member *Member
	for i := range state.Members {
		if state.Members[i].UserID == identity.UserID && state.Members[i].Active {
			member = &state.Members[i]
			break
		}
	}
	if member == nil {
		return "", errors.New("该企业成员尚未同步或已停用")
	}
	matrixUserID := "@" + member.Human + ":" + s.cfg.MatrixDomain
	if s.client != nil {
		var human humanLookup
		if err := s.client.Get(ctx, client.ObjectKey{Name: member.Human, Namespace: s.namespace}, &human); err == nil && human.Status.MatrixUserID != "" {
			matrixUserID = human.Status.MatrixUserID
		}
	}
	ticket := randomString(32)
	entry := &loginTicket{
		UserName:        member.Human,
		DisplayName:     member.Name,
		MatrixUserID:    matrixUserID,
		PermissionLevel: member.PermissionLevel,
		Teams:           append([]string(nil), member.Teams...),
		Workers:         append([]string(nil), member.Workers...),
		Expires:         time.Now().Add(ticketTTL),
	}
	if s.SessionStore != nil {
		if err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			doc.cleanup(now)
			doc.Tickets[ticket] = entry
			return true, nil
		}); err != nil {
			return "", err
		}
		return ticket, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupLocked(time.Now())
	s.tickets[ticket] = entry
	return ticket, nil
}

// ExchangeTicket consumes a one-use ticket and creates a browser session.
// It returns the dashboard login payload and the session.
func (s *Service) ExchangeTicket(ctx context.Context, ticket string) (map[string]any, *Session, error) {
	var cp loginTicket
	if s.SessionStore != nil {
		valid := false
		err := s.mutateSessionDoc(ctx, func(doc *SessionDoc) (bool, error) {
			now := time.Now()
			doc.cleanup(now)
			entry := doc.Tickets[ticket]
			if entry == nil || !now.Before(entry.Expires) {
				if entry != nil {
					delete(doc.Tickets, ticket)
					return true, nil
				}
				return false, nil
			}
			delete(doc.Tickets, ticket)
			cp = *entry
			valid = true
			return true, nil
		})
		if err != nil {
			return nil, nil, err
		}
		if !valid {
			return nil, nil, errors.New("登录凭据无效或已过期")
		}
	} else {
		s.mu.Lock()
		entry := s.tickets[ticket]
		now := time.Now()
		if entry == nil || !now.Before(entry.Expires) {
			delete(s.tickets, ticket)
			s.mu.Unlock()
			return nil, nil, errors.New("登录凭据无效或已过期")
		}
		delete(s.tickets, ticket)
		cp = *entry
		s.mu.Unlock()
	}

	matrixToken := ""
	if s.MatrixToken != nil {
		tokenCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		token, err := s.MatrixToken(tokenCtx, cp.UserName)
		cancel()
		if err == nil {
			matrixToken = token
		} else {
			log.Printf("[enterprise] obtain Matrix token for human %q failed: %v", cp.UserName, err)
		}
	}
	session, err := s.createBrowserSession(ctx, cp.UserName, cp.DisplayName, cp.MatrixUserID, cp.PermissionLevel, cp.Teams, cp.Workers, matrixToken)
	if err != nil {
		return nil, nil, err
	}
	teams := cp.Teams
	if teams == nil {
		teams = []string{}
	}
	payload := map[string]any{
		"name":            cp.UserName,
		"matrixUserId":    cp.MatrixUserID,
		"token":           session.Token,
		"permissionLevel": cp.PermissionLevel,
		"teams":           teams,
	}
	return payload, session, nil
}
