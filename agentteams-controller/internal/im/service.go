package im

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"golang.org/x/sync/singleflight"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	stateCacheTTL     = 2 * time.Second
	defaultRateLimit  = 60
	maxMessageBodyLen = 32 << 10
)

// ChannelInput is the admin PUT body for creating or updating a channel.
// Credential values are write-only: an omitted Credentials map keeps existing
// values, an empty string clears a field, and "***" keeps the existing value
// (so a client can PUT back the redacted view safely).
type ChannelInput struct {
	Platform           string            `json:"platform"`
	Name               string            `json:"name,omitempty"`
	Enabled            *bool             `json:"enabled,omitempty"`
	Options            map[string]string `json:"options,omitempty"`
	Credentials        map[string]string `json:"credentials,omitempty"`
	Routes             []Route           `json:"routes,omitempty"`
	Whitelist          Whitelist         `json:"whitelist,omitempty"`
	RateLimitPerMinute int               `json:"rateLimitPerMinute,omitempty"`
}

// Service is the configurable IM channel service. It owns channel state,
// write-only credentials, connector instances, routing, dedup/rate limiting
// and delivery into AgentTeams.
type Service struct {
	cfg     Config
	store   Store
	secrets SecretStore
	audit   *audit.Client
	now     func() time.Time

	stateMu       sync.Mutex
	stateCacheMu  sync.RWMutex
	stateCache    *State
	stateCacheExp time.Time

	secretMu    sync.Mutex
	secretCache map[string]map[string]string

	connMu     sync.Mutex
	connectors map[string]Connector

	deliverMu sync.RWMutex
	deliverer Deliverer

	dedup   *deduper
	limiter *rateLimiter
	flight  singleflight.Group

	sendAttempts int
	retryBackoff time.Duration
}

// NewService constructs an IM service. cfg.Enabled is informational here;
// callers gate construction/mounting on it.
func NewService(cfg Config, store Store, secrets SecretStore) *Service {
	if store == nil {
		store = NewMemoryStore()
	}
	if secrets == nil {
		secrets = NewMemorySecretStore()
	}
	attempts := cfg.SendRetries
	if attempts <= 0 {
		attempts = 3
	}
	return &Service{
		cfg:          cfg,
		store:        store,
		secrets:      secrets,
		now:          time.Now,
		secretCache:  map[string]map[string]string{},
		connectors:   map[string]Connector{},
		dedup:        newDeduper(8192, time.Hour),
		limiter:      newRateLimiter(time.Minute),
		sendAttempts: attempts,
		retryBackoff: 200 * time.Millisecond,
	}
}

// Config returns the service configuration.
func (s *Service) Config() Config { return s.cfg }

// Enabled reports whether the IM feature flag is on.
func (s *Service) Enabled() bool { return s.cfg.Enabled }

// SetAudit attaches the shared audit client (optional).
func (s *Service) SetAudit(client *audit.Client) { s.audit = client }

// SetDeliverer installs the Matrix/conversation sink. Safe to call once during
// server wiring before requests are served.
func (s *Service) SetDeliverer(d Deliverer) {
	s.deliverMu.Lock()
	s.deliverer = d
	s.deliverMu.Unlock()
}

// Deliverer returns the installed deliverer (may be nil).
func (s *Service) Deliverer() Deliverer {
	s.deliverMu.RLock()
	defer s.deliverMu.RUnlock()
	return s.deliverer
}

func (s *Service) recordAudit(ctx context.Context, ev audit.Event) {
	if s.audit == nil {
		return
	}
	s.audit.Record(ctx, ev)
}

// ---------- state cache ----------

func (s *Service) cachedState(ctx context.Context) (*State, error) {
	s.stateCacheMu.RLock()
	if s.stateCache != nil && s.now().Before(s.stateCacheExp) {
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
	s.stateCache = st
	s.stateCacheExp = s.now().Add(stateCacheTTL)
	s.stateCacheMu.Unlock()
	return st, nil
}

func (s *Service) updateStateCache(st *State) {
	s.stateCacheMu.Lock()
	s.stateCache = st
	s.stateCacheExp = s.now().Add(stateCacheTTL)
	s.stateCacheMu.Unlock()
}

// ---------- connector lookup & gateway ----------

func (s *Service) connectorFor(platform string) (Connector, error) {
	if platform == PlatformMock && !s.cfg.MockMode {
		return nil, Errorf(http.StatusBadRequest, "mock 平台仅在显式开发模式（AGENTTEAMS_IM_MOCK=1）下可用")
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if c, ok := s.connectors[platform]; ok {
		return c, nil
	}
	c, err := Lookup(platform)
	if err != nil {
		return nil, err
	}
	s.connectors[platform] = c
	return c, nil
}

// ---------- credentials cache ----------

func (s *Service) loadCredentials(ctx context.Context, channelID string) (map[string]string, error) {
	s.secretMu.Lock()
	if cached, ok := s.secretCache[channelID]; ok {
		out := cloneStringMap(cached)
		s.secretMu.Unlock()
		return out, nil
	}
	s.secretMu.Unlock()
	raw, err := s.secrets.Get(ctx, channelSecretRef(channelID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	creds := map[string]string{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &creds); err != nil {
			return nil, fmt.Errorf("decode channel credentials: %w", err)
		}
	}
	s.secretMu.Lock()
	s.secretCache[channelID] = cloneStringMap(creds)
	s.secretMu.Unlock()
	return creds, nil
}

func (s *Service) storeCredentials(ctx context.Context, channelID string, creds map[string]string) error {
	if len(creds) == 0 {
		if err := s.secrets.Delete(ctx, channelSecretRef(channelID)); err != nil {
			return err
		}
	} else {
		raw, err := json.Marshal(creds)
		if err != nil {
			return err
		}
		if err := s.secrets.Put(ctx, channelSecretRef(channelID), string(raw)); err != nil {
			return err
		}
	}
	s.secretMu.Lock()
	s.secretCache[channelID] = cloneStringMap(creds)
	s.secretMu.Unlock()
	return nil
}

func credentialFieldNames(creds map[string]string) []string {
	out := make([]string, 0, len(creds))
	for k, v := range creds {
		if strings.TrimSpace(v) != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Service) withCredentials(ctx context.Context, ch *ChannelConfig) (*ChannelConfig, error) {
	creds, err := s.loadCredentials(ctx, ch.ID)
	if err != nil {
		return nil, err
	}
	cp := *ch
	cp.Credentials = creds
	cp.Options = cloneStringMap(ch.Options)
	cp.Routes = append([]Route(nil), ch.Routes...)
	cp.CredentialFields = append([]string(nil), ch.CredentialFields...)
	return &cp, nil
}

// ---------- startup seeding & admin CRUD ----------

// SeedChannels applies startup configuration (file/env). Valid channels are
// upserted over persisted state of the same ID; any invalid channel fails the
// seed without partially applying it.
func (s *Service) SeedChannels(ctx context.Context, seeds []ChannelConfig) error {
	if len(seeds) == 0 {
		return nil
	}
	type prepared struct {
		cfg   ChannelConfig
		creds map[string]string
	}
	preparedSeeds := make([]prepared, 0, len(seeds))
	for i := range seeds {
		ch := seeds[i]
		creds := cloneStringMap(ch.Credentials)
		if creds == nil {
			creds = map[string]string{}
		}
		candidate := ch
		candidate.Credentials = creds
		if err := ValidateChannelConfig(&candidate); err != nil {
			return fmt.Errorf("channel %q: %w", ch.ID, err)
		}
		conn, err := s.connectorFor(ch.Platform)
		if err != nil {
			return fmt.Errorf("channel %q: %w", ch.ID, err)
		}
		if err := conn.ValidateConfig(&candidate); err != nil {
			return fmt.Errorf("channel %q: %w", ch.ID, err)
		}
		preparedSeeds = append(preparedSeeds, prepared{cfg: candidate, creds: creds})
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	st, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	now := s.now().UTC().Format(time.RFC3339)
	for _, p := range preparedSeeds {
		if err := s.storeCredentials(ctx, p.cfg.ID, p.creds); err != nil {
			return err
		}
		ch := p.cfg
		ch.Credentials = nil
		ch.CredentialFields = credentialFieldNames(p.creds)
		if prev := st.Channels[ch.ID]; prev != nil && prev.CreatedAt != "" {
			ch.CreatedAt = prev.CreatedAt
		}
		if ch.CreatedAt == "" {
			ch.CreatedAt = now
		}
		ch.UpdatedAt = now
		cp := ch
		st.Channels[ch.ID] = &cp
	}
	if err := s.store.Save(ctx, st); err != nil {
		return err
	}
	s.updateStateCache(st)
	return nil
}

// Channels lists all channels in redacted view.
func (s *Service) Channels(ctx context.Context) ([]ChannelView, error) {
	st, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(st.Channels))
	for id := range st.Channels {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ChannelView, 0, len(ids))
	for _, id := range ids {
		if ch := st.Channels[id]; ch != nil {
			out = append(out, ch.View())
		}
	}
	return out, nil
}

// Channel returns one redacted channel view.
func (s *Service) Channel(ctx context.Context, id string) (ChannelView, error) {
	st, err := s.cachedState(ctx)
	if err != nil {
		return ChannelView{}, err
	}
	ch := st.Channels[id]
	if ch == nil {
		return ChannelView{}, Errorf(http.StatusNotFound, "IM 通道不存在")
	}
	return ch.View(), nil
}

// PutChannel creates or updates a channel configuration.
func (s *Service) PutChannel(ctx context.Context, id string, input ChannelInput, actor string) (ChannelView, error) {
	if !channelIDPattern.MatchString(id) {
		return ChannelView{}, Errorf(http.StatusBadRequest, "通道 ID 只能包含小写字母、数字、下划线和连字符，且长度不超过 64")
	}
	if strings.TrimSpace(input.Platform) == "" {
		return ChannelView{}, Errorf(http.StatusBadRequest, "platform 不能为空")
	}
	if _, err := s.connectorFor(input.Platform); err != nil {
		return ChannelView{}, err
	}

	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	st, err := s.store.Load(ctx)
	if err != nil {
		return ChannelView{}, err
	}
	existing := st.Channels[id]
	if existing != nil && existing.Platform != input.Platform {
		return ChannelView{}, Errorf(http.StatusConflict, "已存在的通道不能修改 platform")
	}
	oldCreds, err := s.loadCredentials(ctx, id)
	if err != nil {
		return ChannelView{}, err
	}
	creds := cloneStringMap(oldCreds)
	if creds == nil {
		creds = map[string]string{}
	}
	if input.Credentials != nil {
		for k, v := range input.Credentials {
			key := strings.TrimSpace(k)
			if key == "" {
				continue
			}
			value := strings.TrimSpace(v)
			switch {
			case value == "":
				delete(creds, key)
			case value == "***":
				// Keep existing value (redacted round-trip).
			default:
				creds[key] = value
			}
		}
	}

	now := s.now().UTC().Format(time.RFC3339)
	cfg := &ChannelConfig{
		ID:                 id,
		Platform:           input.Platform,
		Name:               strings.TrimSpace(input.Name),
		Enabled:            false,
		Options:            cloneStringMap(input.Options),
		Routes:             append([]Route(nil), input.Routes...),
		Whitelist:          input.Whitelist,
		RateLimitPerMinute: input.RateLimitPerMinute,
	}
	if cfg.RateLimitPerMinute == 0 {
		cfg.RateLimitPerMinute = defaultRateLimit
	}
	if existing != nil {
		cfg.Enabled = existing.Enabled
		cfg.CreatedAt = existing.CreatedAt
	}
	if input.Enabled != nil {
		cfg.Enabled = *input.Enabled
	}
	if cfg.CreatedAt == "" {
		cfg.CreatedAt = now
	}
	cfg.UpdatedAt = now
	cfg.Credentials = creds
	if err := ValidateChannelConfig(cfg); err != nil {
		return ChannelView{}, err
	}
	conn, err := s.connectorFor(cfg.Platform)
	if err != nil {
		return ChannelView{}, err
	}
	if err := conn.ValidateConfig(cfg); err != nil {
		return ChannelView{}, err
	}

	if err := s.storeCredentials(ctx, id, creds); err != nil {
		return ChannelView{}, err
	}
	persisted := *cfg
	persisted.Credentials = nil
	persisted.CredentialFields = credentialFieldNames(creds)
	st.Channels[id] = &persisted
	if err := s.store.Save(ctx, st); err != nil {
		return ChannelView{}, err
	}
	s.updateStateCache(st)
	s.recordAudit(ctx, audit.Event{
		Who:    actor,
		Role:   "admin",
		Target: id,
		Action: "im_channel_update",
		Detail: fmt.Sprintf("platform=%s enabled=%t credentialFields=%s", cfg.Platform, cfg.Enabled, strings.Join(persisted.CredentialFields, ",")),
	})
	return persisted.View(), nil
}

// DeleteChannel removes a channel and clears its stored credentials.
func (s *Service) DeleteChannel(ctx context.Context, id, actor string) error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	st, err := s.store.Load(ctx)
	if err != nil {
		return err
	}
	if st.Channels[id] == nil {
		return Errorf(http.StatusNotFound, "IM 通道不存在")
	}
	delete(st.Channels, id)
	if err := s.secrets.Delete(ctx, channelSecretRef(id)); err != nil {
		return err
	}
	s.secretMu.Lock()
	delete(s.secretCache, id)
	s.secretMu.Unlock()
	if err := s.store.Save(ctx, st); err != nil {
		return err
	}
	s.updateStateCache(st)
	s.recordAudit(ctx, audit.Event{
		Who:    actor,
		Role:   "admin",
		Target: id,
		Action: "im_channel_delete",
	})
	return nil
}

// Health checks a channel's configuration and connector health.
func (s *Service) Health(ctx context.Context, id string) (HealthStatus, error) {
	st, err := s.cachedState(ctx)
	if err != nil {
		return HealthStatus{}, err
	}
	ch := st.Channels[id]
	if ch == nil {
		return HealthStatus{}, Errorf(http.StatusNotFound, "IM 通道不存在")
	}
	conn, err := s.connectorFor(ch.Platform)
	if err != nil {
		return HealthStatus{}, err
	}
	cfg, err := s.withCredentials(ctx, ch)
	if err != nil {
		return HealthStatus{}, err
	}
	status := conn.Health(ctx, cfg)
	status.Platform = ch.Platform
	status.Enabled = ch.Enabled
	status.CheckedAt = s.now().UTC().Format(time.RFC3339)
	if !ch.Enabled {
		status.OK = false
		status.Message = "通道未启用"
	}
	return status, nil
}

// ---------- inbound callback handling ----------

// HandleCallback processes an inbound platform callback for channelID.
func (s *Service) HandleCallback(ctx context.Context, channelID string, req CallbackRequest) (*CallbackResult, error) {
	if len(req.Body) > maxMessageBodyLen {
		return nil, Errorf(http.StatusRequestEntityTooLarge, "回调请求体过大")
	}
	st, err := s.cachedState(ctx)
	if err != nil {
		return nil, err
	}
	ch := st.Channels[channelID]
	if ch == nil {
		return nil, Errorf(http.StatusNotFound, "IM 通道不存在")
	}
	if !ch.Enabled {
		return nil, Errorf(http.StatusNotFound, "IM 通道未启用")
	}
	conn, err := s.connectorFor(ch.Platform)
	if err != nil {
		return nil, err
	}
	cfg, err := s.withCredentials(ctx, ch)
	if err != nil {
		return nil, err
	}
	result, err := conn.HandleCallback(ctx, cfg, req)
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = &CallbackResult{Status: http.StatusOK}
	}
	for i := range result.Messages {
		msg := result.Messages[i]
		msg.ChannelID = channelID
		msg.Platform = ch.Platform
		msg.Text = strings.TrimSpace(msg.Text)
		if msg.ChatType == "" {
			msg.ChatType = "single"
		}
		if msg.ID == "" {
			msg.ID = fallbackMessageID(msg)
		}
		if msg.Text == "" {
			continue
		}
		if err := s.processInbound(ctx, cfg, msg); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func fallbackMessageID(msg Message) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d|%s", msg.Platform, msg.SenderID, msg.ChatID, msg.Timestamp, msg.Text)))
	return "sha256:" + hex.EncodeToString(sum[:12])
}

func (s *Service) processInbound(ctx context.Context, cfg *ChannelConfig, msg Message) error {
	key := fmt.Sprintf("cb:%s:%s", cfg.ID, msg.ID)
	if s.dedup.seen(key, s.now()) {
		return nil
	}
	if !senderAllowed(cfg.Whitelist, msg) {
		log.FromContext(ctx).Info("IM inbound dropped: not whitelisted", "channel", cfg.ID, "sender", msg.SenderID)
		return nil
	}
	route, ok := matchRoute(cfg.Routes, msg)
	if !ok {
		log.FromContext(ctx).Info("IM inbound dropped: no matching route", "channel", cfg.ID, "sender", msg.SenderID)
		return nil
	}
	if !s.limiter.allow("channel:"+cfg.ID, cfg.RateLimitPerMinute, s.now()) {
		log.FromContext(ctx).Info("IM inbound dropped: rate limited", "channel", cfg.ID, "sender", msg.SenderID)
		return nil
	}
	_, err, _ := s.flight.Do(key, func() (any, error) {
		if s.dedup.seen(key, s.now()) {
			return nil, nil
		}
		deliverer := s.Deliverer()
		if deliverer == nil {
			return nil, Errorf(http.StatusServiceUnavailable, "消息投递通道未就绪")
		}
		receipt, err := deliverer.DeliverInbound(ctx, InboundDelivery{
			ChannelID: cfg.ID,
			Platform:  cfg.Platform,
			Message:   msg,
			Route:     route,
		})
		if err != nil {
			return nil, err
		}
		s.dedup.add(key, s.now())
		if receipt.RoomID != "" {
			s.addBinding(ctx, RoomBinding{
				RoomID:             receipt.RoomID,
				ChannelID:          cfg.ID,
				ChatID:             msg.ChatID,
				ChatType:           msg.ChatType,
				SenderID:           msg.SenderID,
				SenderMatrixUserID: receipt.SenderMatrixUserID,
				HumanName:          receipt.HumanName,
				RouteName:          route.Name,
				UpdatedAt:          s.now().UTC().Format(time.RFC3339),
			})
		}
		s.recordAudit(ctx, audit.Event{
			Who:    msg.SenderID,
			Role:   "external",
			Target: cfg.ID,
			Action: "im_message_inbound",
			Detail: fmt.Sprintf("platform=%s route=%s room=%s", cfg.Platform, route.Name, receipt.RoomID),
		})
		return nil, nil
	})
	return err
}

func senderAllowed(w Whitelist, msg Message) bool {
	if len(w.SenderIDs) > 0 && !containsString(w.SenderIDs, msg.SenderID) {
		return false
	}
	if len(w.ChatIDs) > 0 && !containsString(w.ChatIDs, msg.ChatID) {
		return false
	}
	return true
}

func matchRoute(routes []Route, msg Message) (Route, bool) {
	for _, r := range routes {
		m := r.Match
		if !m.Default && len(m.SenderIDs) == 0 && len(m.ChatIDs) == 0 && len(m.Prefixes) == 0 {
			// An empty match behaves as a catch-all route.
			return r, true
		}
		if len(m.SenderIDs) > 0 && !containsString(m.SenderIDs, msg.SenderID) {
			continue
		}
		if len(m.ChatIDs) > 0 && !containsString(m.ChatIDs, msg.ChatID) {
			continue
		}
		if len(m.Prefixes) > 0 {
			matched := false
			text := strings.ToLower(strings.TrimSpace(msg.Text))
			for _, p := range m.Prefixes {
				if p != "" && strings.HasPrefix(text, strings.ToLower(p)) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		return r, true
	}
	return Route{}, false
}

func containsString(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// ---------- room reply bindings ----------

func (s *Service) addBinding(ctx context.Context, binding RoomBinding) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	st, err := s.store.Load(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "IM save room binding: load state")
		return
	}
	changed := false
	for i := range st.Bindings {
		b := &st.Bindings[i]
		if b.RoomID == binding.RoomID && b.ChannelID == binding.ChannelID && b.ChatID == binding.ChatID {
			if b.SenderID != binding.SenderID || b.SenderMatrixUserID != binding.SenderMatrixUserID || b.HumanName != binding.HumanName || b.RouteName != binding.RouteName || b.ChatType != binding.ChatType {
				b.SenderID = binding.SenderID
				b.SenderMatrixUserID = binding.SenderMatrixUserID
				b.HumanName = binding.HumanName
				b.RouteName = binding.RouteName
				b.ChatType = binding.ChatType
				b.UpdatedAt = binding.UpdatedAt
				changed = true
			}
			if changed {
				if err := s.store.Save(ctx, st); err != nil {
					log.FromContext(ctx).Error(err, "IM save room binding")
				} else {
					s.updateStateCache(st)
				}
			}
			return
		}
	}
	st.Bindings = append(st.Bindings, binding)
	if len(st.Bindings) > maxRoomBindings {
		st.Bindings = st.Bindings[len(st.Bindings)-maxRoomBindings:]
	}
	if err := s.store.Save(ctx, st); err != nil {
		log.FromContext(ctx).Error(err, "IM save room binding")
		return
	}
	s.updateStateCache(st)
}

func (s *Service) bindingsForRoom(ctx context.Context, roomID string) []RoomBinding {
	st, err := s.cachedState(ctx)
	if err != nil {
		return nil
	}
	var out []RoomBinding
	for _, b := range st.Bindings {
		if b.RoomID == roomID {
			out = append(out, b)
		}
	}
	return out
}

// RelayFromMatrix forwards an agent/room reply in roomID back to every IM
// conversation bound to that room. Messages sent by the bound Human identity
// itself are skipped to avoid echoing inbound IM messages.
func (s *Service) RelayFromMatrix(ctx context.Context, roomID, sender, body, eventID string) error {
	text := strings.TrimSpace(body)
	if text == "" || roomID == "" {
		return nil
	}
	bindings := s.bindingsForRoom(ctx, roomID)
	if len(bindings) == 0 {
		return nil
	}
	var firstErr error
	for _, b := range bindings {
		if b.SenderMatrixUserID != "" && sender == b.SenderMatrixUserID {
			continue
		}
		key := fmt.Sprintf("relay:%s:%s:%s", b.ChannelID, b.ChatID, eventID)
		if eventID != "" && s.dedup.seen(key, s.now()) {
			continue
		}
		st, err := s.cachedState(ctx)
		if err != nil {
			return err
		}
		ch := st.Channels[b.ChannelID]
		if ch == nil || !ch.Enabled {
			continue
		}
		conn, err := s.connectorFor(ch.Platform)
		if err != nil {
			continue
		}
		cfg, err := s.withCredentials(ctx, ch)
		if err != nil {
			continue
		}
		target := OutboundTarget{ID: b.ChatID, Kind: "chat"}
		if b.ChatType != "group" {
			target = OutboundTarget{ID: b.SenderID, Kind: "user"}
		}
		if _, err := s.sendWithRetry(ctx, conn, cfg, target, OutboundMessage{Text: text}); err != nil {
			log.FromContext(ctx).Error(err, "IM relay from Matrix failed", "channel", b.ChannelID, "room", roomID)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if eventID != "" {
			s.dedup.add(key, s.now())
		}
		s.recordAudit(ctx, audit.Event{
			Who:    sender,
			Role:   "agent",
			Target: b.ChannelID,
			Action: "im_message_outbound",
			Detail: fmt.Sprintf("platform=%s reply=matrix", ch.Platform),
		})
	}
	return firstErr
}

// ---------- outbound send ----------

// Send delivers an explicit outbound notification to a channel target.
func (s *Service) Send(ctx context.Context, channelID string, target OutboundTarget, msg OutboundMessage, actor string) (SendResult, error) {
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return SendResult{}, Errorf(http.StatusBadRequest, "消息内容不能为空")
	}
	if strings.TrimSpace(target.ID) == "" {
		return SendResult{}, Errorf(http.StatusBadRequest, "目标 ID 不能为空")
	}
	st, err := s.cachedState(ctx)
	if err != nil {
		return SendResult{}, err
	}
	ch := st.Channels[channelID]
	if ch == nil {
		return SendResult{}, Errorf(http.StatusNotFound, "IM 通道不存在")
	}
	if !ch.Enabled {
		return SendResult{}, Errorf(http.StatusConflict, "IM 通道未启用")
	}
	conn, err := s.connectorFor(ch.Platform)
	if err != nil {
		return SendResult{}, err
	}
	cfg, err := s.withCredentials(ctx, ch)
	if err != nil {
		return SendResult{}, err
	}
	res, err := s.sendWithRetry(ctx, conn, cfg, target, OutboundMessage{Text: text, ReplyTo: msg.ReplyTo})
	if err != nil {
		return SendResult{}, err
	}
	s.recordAudit(ctx, audit.Event{
		Who:    actor,
		Role:   "admin",
		Target: channelID,
		Action: "im_message_outbound",
		Detail: fmt.Sprintf("platform=%s explicit=true", ch.Platform),
	})
	return res, nil
}

func (s *Service) sendWithRetry(ctx context.Context, conn Connector, cfg *ChannelConfig, target OutboundTarget, msg OutboundMessage) (SendResult, error) {
	attempts := s.sendAttempts
	if attempts <= 0 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := s.retryBackoff * time.Duration(1<<uint(attempt-1))
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return SendResult{}, ctx.Err()
			}
		}
		res, err := conn.Send(ctx, cfg, target, msg)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !retryableSendError(err) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("send failed")
	}
	return SendResult{}, lastErr
}

// retryableSendError classifies connector send failures: network errors and
// 5xx/429 are retried; explicit 4xx client errors are permanent. Coded errors
// without a status are treated as retryable unless 400-499.
func retryableSendError(err error) bool {
	var coded *Error
	if errors.As(err, &coded) && coded.Status >= 400 && coded.Status < 500 && coded.Status != http.StatusTooManyRequests {
		return false
	}
	return true
}
