package quota

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
)

const maxCASRetries = 64

// Service is the quota engine: policy storage + inheritance, metering
// (usage events and per-subject ledgers), reservation-based enforcement and
// query/reconcile operations.
type Service struct {
	cfg   Config
	store Store
	audit *audit.Client
	now   func() time.Time

	mu    sync.Mutex
	cache map[string]cachedPolicy
}

type cachedPolicy struct {
	policy  Policy
	exists  bool
	expires time.Time
}

// NewService constructs a quota service. auditClient may be nil.
func NewService(cfg Config, store Store, auditClient *audit.Client) *Service {
	if cfg.Org == "" {
		cfg.Org = DefaultOrg
	}
	if cfg.ReservationTTL <= 0 {
		cfg.ReservationTTL = 72 * time.Hour
	}
	return &Service{cfg: cfg, store: store, audit: auditClient, now: time.Now, cache: map[string]cachedPolicy{}}
}

// Config returns the service configuration.
func (s *Service) Config() Config { return s.cfg }

// Enabled reports whether the quota feature is active.
func (s *Service) Enabled() bool { return s != nil && s.cfg.Enabled }

// SetNow overrides the clock for tests.
func (s *Service) SetNow(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

func (s *Service) org() Subject { return Subject{Kind: KindOrg, Name: s.cfg.Org} }

// chain returns the ordered hierarchy [leaf, ..., Org] for subject. It is
// used for inheritance and for updating ancestor ledgers with the same usage.
func (s *Service) chain(subject Subject, team string) []Subject {
	org := s.org()
	out := []Subject{subject}
	add := func(kind, name string) {
		if name == "" {
			return
		}
		cand := Subject{Kind: kind, Name: name}
		if !cand.Valid() {
			return
		}
		for _, existing := range out {
			if existing == cand {
				return
			}
		}
		out = append(out, cand)
	}
	switch subject.Kind {
	case KindOrg:
		return out
	case KindTeam:
		return append(out, org)
	case KindHuman, KindWorker:
		add(KindTeam, team)
		add(KindOrg, org.Name)
	case KindEndpoint, KindIMChannel:
		add(KindTeam, team)
		add(KindOrg, org.Name)
	default:
		add(KindOrg, org.Name)
	}
	return out
}

func (s *Service) getPolicyCached(ctx context.Context, subject Subject) (Policy, bool, error) {
	if s.cfg.PolicyCacheTTL > 0 {
		s.mu.Lock()
		if c, ok := s.cache[subject.String()]; ok && s.now().Before(c.expires) {
			s.mu.Unlock()
			return c.policy, c.exists, nil
		}
		s.mu.Unlock()
	}
	p, _, exists, err := s.store.GetPolicy(ctx, subject)
	if err != nil {
		return Policy{}, false, err
	}
	if !exists {
		p = Policy{Subject: subject, Limits: []Limit{}}
	}
	if s.cfg.PolicyCacheTTL > 0 {
		s.mu.Lock()
		s.cache[subject.String()] = cachedPolicy{policy: p, exists: exists, expires: s.now().Add(s.cfg.PolicyCacheTTL)}
		s.mu.Unlock()
	}
	return p, exists, nil
}

func (s *Service) invalidatePolicy(subject Subject) {
	s.mu.Lock()
	delete(s.cache, subject.String())
	s.mu.Unlock()
}

func (s *Service) mutateLedger(ctx context.Context, subject Subject, fn func(*Ledger) error) error {
	var lastErr error
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		l, etag, exists, err := s.store.GetLedger(ctx, subject)
		if err != nil {
			return err
		}
		if l.Buckets == nil {
			l.Buckets = map[string]*Bucket{}
		}
		if err := fn(&l); err != nil {
			return err
		}
		l.Revision++
		err = s.store.PutLedger(ctx, subject, l, etag, exists)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrConflict) {
			lastErr = err
			// Tiny jittered backoff to break lockstep contention.
			time.Sleep(time.Duration(attempt%4) * 200 * time.Microsecond)
			continue
		}
		return err
	}
	_ = lastErr
	return fmt.Errorf("%w: conditional write retry exhausted", ErrUnavailable)
}

func ensureBucket(l *Ledger, key string) *Bucket {
	b := l.Buckets[key]
	if b == nil {
		b = &Bucket{}
		l.Buckets[key] = b
	}
	if b.Reservations == nil {
		b.Reservations = map[string]Reservation{}
	}
	return b
}

func bucketKeys(dimension string, now time.Time) []string {
	keys := make([]string, 0, len(counterWindows))
	if IsGauge(dimension) {
		windows := []string{WindowTotal}
		for _, w := range windows {
			keys = append(keys, BucketKey(dimension, w, PeriodKey(w, now)))
		}
		return keys
	}
	for _, w := range counterWindows {
		keys = append(keys, BucketKey(dimension, w, PeriodKey(w, now)))
	}
	return keys
}

func bucketUsed(l *Ledger, dimension, window string, now time.Time, gauge bool) int64 {
	b := l.Buckets[BucketKey(dimension, window, PeriodKey(window, now))]
	if gauge {
		return b.Active()
	}
	return b.Total()
}

// AcquireRequest asks to reserve quantity of a dimension for a subject.
type AcquireRequest struct {
	Subject   Subject
	Team      string
	Dimension string
	Quantity  int64
	Source    string
	Ref       string
	Actor     string
	Role      string
	// KeepRef persists a durable lease reference released by ReleaseRef(ref)
	// later (task / worker lifecycle). Short-lived callers release the Lease
	// directly and leave it false.
	KeepRef bool
	TTL     time.Duration
}

// Lease is an active reservation. Commit converts a counter reservation into
// committed usage; Release drops an uncommitted reservation. Both are
// idempotent and safe to call more than once.
type Lease struct {
	svc       *Service
	token     string
	chain     []Subject
	keys      []string
	counter   bool
	qty       int64
	ref       string
	subject   Subject
	team      string
	dimension string
	source    string
	actor     string
	eventID   string
	committed bool
	released  bool
	mu        sync.Mutex
}

// Token returns the reservation id ("" for a no-op lease).
func (l *Lease) Token() string {
	if l == nil {
		return ""
	}
	return l.token
}

// Commit finalizes the reservation.
func (l *Lease) Commit(ctx context.Context) error {
	if l == nil || l.svc == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.committed {
		return nil
	}
	if !l.counter {
		// Gauge reservations stay active until Release.
		l.committed = true
		return nil
	}
	// Committing a counter reservation meters the same quantity as recorded
	// usage, so append an idempotent UsageEvent alongside the ledger update.
	var ev UsageEvent
	writeEvent := l.subject.Valid() && l.dimension != ""
	if writeEvent {
		if l.eventID == "" {
			l.eventID = NewEventID()
		}
		source := l.source
		if source == "" {
			source = "control-plane"
		}
		ev = UsageEvent{
			ID:        l.eventID,
			TS:        l.svc.now().UTC(),
			Subject:   l.subject,
			Team:      l.team,
			Dimension: l.dimension,
			Quantity:  l.qty,
			Source:    source,
			Ref:       l.ref,
			Actor:     l.actor,
		}
		if _, err := l.svc.store.PutEvent(ctx, ev); err != nil {
			return err
		}
	}
	for _, level := range l.chain {
		subject := level
		err := l.svc.mutateLedger(ctx, subject, func(led *Ledger) error {
			for _, key := range l.keys {
				b := led.Buckets[key]
				if b == nil {
					continue
				}
				r, ok := b.Reservations[l.token]
				if !ok {
					continue
				}
				b.Used += r.Quantity
				delete(b.Reservations, l.token)
			}
			return nil
		})
		if err != nil {
			if writeEvent {
				_ = l.svc.store.DeleteObject(ctx, eventKey(ev))
			}
			return err
		}
	}
	l.committed = true
	l.svc.deleteLeaseRef(ctx, l.ref)
	return nil
}

// Release drops the reservation (idempotent).
func (l *Lease) Release(ctx context.Context) error {
	if l == nil || l.svc == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	var firstErr error
	for _, level := range l.chain {
		subject := level
		err := l.svc.mutateLedger(ctx, subject, func(led *Ledger) error {
			removeReservation(led, l.keys, l.token)
			return nil
		})
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		l.released = true
		l.svc.deleteLeaseRef(ctx, l.ref)
	}
	return firstErr
}

func removeReservation(led *Ledger, keys []string, token string) {
	for _, key := range keys {
		b := led.Buckets[key]
		if b == nil {
			continue
		}
		delete(b.Reservations, token)
		if b.Used == 0 && len(b.Reservations) == 0 {
			delete(led.Buckets, key)
		}
	}
}

func (s *Service) auditEvent(ctx context.Context, actor, role, action string, target Subject, detail string) {
	if s.audit == nil {
		return
	}
	if actor == "" {
		actor = "quota"
	}
	if role == "" {
		role = "admin"
	}
	s.audit.Record(ctx, audit.Event{Who: actor, Role: role, Target: target.String(), Action: action, Detail: detail})
}

// Acquire reserves Quantity of Dimension for Subject while enforcing every
// applicable policy along the subject hierarchy. It returns a non-nil
// ExceededError with Hard=false when an overage=warn rule is crossed (the
// caller proceeds); a Hard=true ExceededError is returned together with a nil
// lease and nil error when a hard rule blocks the operation.
func (s *Service) Acquire(ctx context.Context, req AcquireRequest) (*Lease, *ExceededError, error) {
	if !s.Enabled() {
		return nil, nil, nil
	}
	if !req.Subject.Valid() {
		return nil, nil, fmt.Errorf("invalid subject")
	}
	if !KnownDimension(req.Dimension) {
		return nil, nil, fmt.Errorf("unknown quota dimension %q", req.Dimension)
	}
	if req.Quantity <= 0 {
		return nil, nil, fmt.Errorf("quantity must be positive")
	}
	now := s.now()
	chain := s.chain(req.Subject, req.Team)
	token := newToken()
	gauge := IsGauge(req.Dimension)
	keys := bucketKeys(req.Dimension, now)
	ttl := req.TTL
	if ttl <= 0 {
		ttl = s.cfg.ReservationTTL
	}
	expires := now.Add(ttl)

	var acquireErr error
	var warning *ExceededError
	acquired := make([]Subject, 0, len(chain))

	for _, level := range chain {
		policy, _, err := s.getPolicyCached(ctx, level)
		if err != nil {
			acquireErr = err
			break
		}
		rules := rulesFor(policy, req.Dimension)
		subject := level
		err = s.mutateLedger(ctx, subject, func(led *Ledger) error {
			for _, rule := range rules {
				used := bucketUsed(led, req.Dimension, rule.Window, now, gauge)
				projected := used + req.Quantity
				if projected > rule.Limit {
					ex := &ExceededError{
						Dimension: req.Dimension,
						Limit:     rule.Limit,
						Used:      used,
						Window:    rule.Window,
						ResetAt:   ResetAt(rule.Window, now),
						Overage:   rule.Overage,
						Action:    ActionFor(req.Dimension),
						Subject:   req.Subject.String(),
						Level:     subject.String(),
						Hard:      rule.Hard(),
						Message:   exceededMessage(req.Subject, req.Dimension, rule, used),
					}
					if rule.Hard() {
						return ex
					}
					if warning == nil || ex.Used*100/ex.Limit > warning.Used*100/warning.Limit {
						warning = ex
					}
				}
			}
			for _, key := range keys {
				b := ensureBucket(led, key)
				b.Reservations[token] = Reservation{Quantity: req.Quantity, ExpiresAt: expires}
			}
			return nil
		})
		if err != nil {
			var ex *ExceededError
			if errors.As(err, &ex) {
				// Hard limit hit: roll back any earlier levels.
				for _, done := range acquired {
					_ = s.mutateLedger(ctx, done, func(led *Ledger) error {
						removeReservation(led, keys, token)
						return nil
					})
				}
				s.auditEvent(ctx, req.Actor, req.Role, "quota_exceeded", req.Subject, auditDetail(ex, req.Ref))
				return nil, ex, nil
			}
			acquireErr = err
			break
		}
		acquired = append(acquired, level)
	}
	if acquireErr != nil {
		// Roll back partial reservations and fail closed.
		for _, done := range acquired {
			_ = s.mutateLedger(ctx, done, func(led *Ledger) error {
				removeReservation(led, keys, token)
				return nil
			})
		}
		return nil, nil, acquireErr
	}

	lease := &Lease{
		svc:       s,
		token:     token,
		chain:     chain,
		keys:      keys,
		counter:   !gauge,
		qty:       req.Quantity,
		ref:       req.Ref,
		subject:   req.Subject,
		team:      req.Team,
		dimension: req.Dimension,
		source:    req.Source,
		actor:     req.Actor,
	}
	if req.Source == "" {
		lease.source = "control-plane"
	}
	if req.KeepRef && req.Ref != "" {
		if err := s.putLeaseRef(ctx, LeaseRef{Ref: req.Ref, Token: token, Chain: chain, Keys: keys, Counter: !gauge, ExpiresAt: expires}); err != nil {
			_ = lease.Release(ctx)
			return nil, nil, err
		}
	}
	if warning != nil {
		s.auditEvent(ctx, req.Actor, req.Role, "quota_degrade", req.Subject, auditDetail(warning, req.Ref))
	}
	if warning == nil {
		if ex, err := s.evaluateBinding(ctx, chain, req.Subject, req.Dimension, now); err == nil && ex != nil {
			// Advisory only: the reservation was admitted atomically above.
			// Soft-threshold and warn-level crossings inform callers; they
			// never reject an already-admitted request.
			ex.Hard = false
			warning = ex
			s.auditEvent(ctx, req.Actor, req.Role, "quota_degrade", req.Subject, auditDetail(ex, req.Ref))
		}
	}
	return lease, warning, nil
}

func rulesFor(p Policy, dim string) []Limit {
	var out []Limit
	for _, l := range p.Limits {
		if l.Dimension == dim {
			out = append(out, l)
		}
	}
	return out
}

func exceededMessage(subject Subject, dim string, rule Limit, used int64) string {
	unit := "units"
	if strings.HasPrefix(dim, "usage.tokens") {
		unit = "tokens"
	} else if strings.HasPrefix(dim, "storage.") {
		unit = "bytes"
	}
	window := rule.Window
	if window == "" || window == WindowTotal {
		window = "total"
	}
	return fmt.Sprintf("quota exceeded for %s %s: used %d/%d (%s window)", subject.String(), dim, used, rule.Limit, window) + " " + unit
}

func auditDetail(ex *ExceededError, ref string) string {
	detail := fmt.Sprintf("dimension=%s limit=%d used=%d window=%s overage=%s level=%s", ex.Dimension, ex.Limit, ex.Used, ex.Window, ex.Overage, ex.Level)
	if ref != "" {
		detail += " ref=" + ref
	}
	return detail
}

// evaluateBinding returns the most restrictive rule state for subject+dim.
func (s *Service) evaluateBinding(ctx context.Context, chain []Subject, subject Subject, dimension string, now time.Time) (*ExceededError, error) {
	gauge := IsGauge(dimension)
	var bestHard, bestWarn, bestSoft *ExceededError
	better := func(cand, cur *ExceededError) bool {
		if cur == nil {
			return true
		}
		return ratio(cand) > ratio(cur)
	}
	for _, level := range chain {
		policy, _, err := s.getPolicyCached(ctx, level)
		if err != nil {
			return nil, err
		}
		rules := rulesFor(policy, dimension)
		if len(rules) == 0 {
			continue
		}
		led, _, _, err := s.store.GetLedger(ctx, level)
		if err != nil {
			return nil, err
		}
		for _, rule := range rules {
			used := bucketUsed(&led, dimension, rule.Window, now, gauge)
			ex := &ExceededError{
				Dimension: dimension,
				Limit:     rule.Limit,
				Used:      used,
				Window:    rule.Window,
				ResetAt:   ResetAt(rule.Window, now),
				Overage:   rule.Overage,
				Action:    ActionFor(dimension),
				Subject:   subject.String(),
				Level:     level.String(),
				Message:   exceededMessage(subject, dimension, rule, used),
			}
			switch {
			case used >= rule.Limit:
				if rule.Hard() {
					ex.Hard = true
					if better(ex, bestHard) {
						bestHard = ex
					}
				} else if better(ex, bestWarn) {
					bestWarn = ex
				}
			case rule.SoftPct > 0 && used*100 >= rule.Limit*int64(rule.SoftPct):
				if better(ex, bestSoft) {
					bestSoft = ex
				}
			}
		}
	}
	if bestHard != nil {
		return bestHard, nil
	}
	if bestWarn != nil {
		return bestWarn, nil
	}
	return bestSoft, nil
}

func ratio(e *ExceededError) int64 {
	if e == nil || e.Limit <= 0 {
		return 0
	}
	return e.Used * 10000 / e.Limit
}

// RecordRequest meters a committed quantity (additive counter dimension).
type RecordRequest struct {
	EventID   string
	TS        time.Time
	Subject   Subject
	Team      string
	Dimension string
	Quantity  int64
	Source    string
	Ref       string
	Actor     string
	Role      string
}

// Record adds Quantity to the durable ledger and appends an idempotent usage
// event. For counter dimensions Quantity may be negative to release storage
// usage; the ledger never goes below zero. It returns created=false for a
// duplicate EventID. The returned ExceededError is advisory (the usage has
// already been recorded) and describes the binding limit state afterwards.
func (s *Service) Record(ctx context.Context, req RecordRequest) (bool, *ExceededError, error) {
	if !s.Enabled() {
		return false, nil, nil
	}
	if !req.Subject.Valid() {
		return false, nil, fmt.Errorf("invalid subject")
	}
	if !KnownDimension(req.Dimension) {
		return false, nil, fmt.Errorf("unknown quota dimension %q", req.Dimension)
	}
	if IsGauge(req.Dimension) {
		return false, nil, fmt.Errorf("dimension %q is reservation-based; use Acquire", req.Dimension)
	}
	if req.Quantity == 0 {
		return false, nil, fmt.Errorf("quantity must be non-zero")
	}
	now := s.now()
	if req.TS.IsZero() {
		req.TS = now
	}
	if req.EventID == "" {
		req.EventID = NewEventID()
	}
	if req.Source == "" {
		req.Source = "control-plane"
	}
	ev := UsageEvent{ID: req.EventID, TS: req.TS.UTC(), Subject: req.Subject, Team: req.Team, Dimension: req.Dimension, Quantity: req.Quantity, Source: req.Source, Ref: req.Ref, Actor: req.Actor}
	created, err := s.store.PutEvent(ctx, ev)
	if err != nil {
		return false, nil, err
	}
	if !created {
		return false, nil, nil
	}
	chain := s.chain(req.Subject, req.Team)
	keys := bucketKeys(req.Dimension, now)
	for _, level := range chain {
		subject := level
		err := s.mutateLedger(ctx, subject, func(led *Ledger) error {
			for _, key := range keys {
				b := ensureBucket(led, key)
				b.Used += req.Quantity
				if b.Used < 0 {
					b.Used = 0
				}
				if b.Used == 0 && len(b.Reservations) == 0 {
					delete(led.Buckets, key)
				}
			}
			return nil
		})
		if err != nil {
			// Remove the event so a retry can meter it once storage recovers.
			_ = s.store.DeleteObject(ctx, eventKey(ev))
			return false, nil, err
		}
	}
	ex, err := s.evaluateBinding(ctx, chain, req.Subject, req.Dimension, now)
	if err != nil {
		return true, nil, nil
	}
	if ex != nil {
		action := "quota_degrade"
		if ex.Used >= ex.Limit && ex.Hard {
			action = "quota_exceeded"
		}
		s.auditEvent(ctx, req.Actor, req.Role, action, req.Subject, auditDetail(ex, req.Ref))
	}
	return true, ex, nil
}

func (s *Service) putLeaseRef(ctx context.Context, ref LeaseRef) error {
	data, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	return s.store.PutObject(ctx, leaseRefKey(ref.Ref), data)
}

func (s *Service) deleteLeaseRef(ctx context.Context, ref string) {
	if ref == "" {
		return
	}
	if err := s.store.DeleteObject(ctx, leaseRefKey(ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("[WARN] quota: delete lease ref %s: %v", ref, err)
	}
}

// ReleaseRef releases a previously acquired KeepRef lease by its reference.
func (s *Service) ReleaseRef(ctx context.Context, ref string) error {
	if !s.Enabled() || ref == "" {
		return nil
	}
	data, err := s.store.GetObject(ctx, leaseRefKey(ref))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var lref LeaseRef
	if err := json.Unmarshal(data, &lref); err != nil {
		return nil
	}
	lease := &Lease{svc: s, token: lref.Token, chain: lref.Chain, keys: lref.Keys, counter: lref.Counter, ref: ref}
	return lease.Release(ctx)
}

// DimensionStatus is the public view of one dimension for a subject.
type DimensionStatus struct {
	Used      int64  `json:"used"`
	Limit     int64  `json:"limit"`
	Remaining int64  `json:"remaining"`
	Window    string `json:"window"`
	ResetAt   string `json:"resetAt,omitempty"`
	SoftPct   int    `json:"softPct,omitempty"`
	Overage   string `json:"overage"`
	State     string `json:"state"` // ok | soft | exceeded
	Level     string `json:"level,omitempty"`
}

// StatusResponse is the response of GET /api/v1/quotas/status.
type StatusResponse struct {
	Subject     Subject                    `json:"subject"`
	GeneratedAt string                     `json:"generatedAt"`
	Dimensions  map[string]DimensionStatus `json:"dimensions"`
	Degraded    []DegradedState            `json:"degraded"`
}

// DegradedState lists a soft or exceeded rule along the hierarchy.
type DegradedState struct {
	Dimension string `json:"dimension"`
	Level     string `json:"level"`
	State     string `json:"state"`
	Overage   string `json:"overage"`
	Used      int64  `json:"used"`
	Limit     int64  `json:"limit"`
}

// Status computes the effective quota status for subject (with hierarchy).
func (s *Service) Status(ctx context.Context, subject Subject, team string) (StatusResponse, error) {
	resp := StatusResponse{Subject: subject, GeneratedAt: s.now().UTC().Format(time.RFC3339), Dimensions: map[string]DimensionStatus{}, Degraded: []DegradedState{}}
	if !subject.Valid() {
		return resp, fmt.Errorf("invalid subject")
	}
	if !s.Enabled() {
		return resp, nil
	}
	now := s.now()
	chain := s.chain(subject, team)
	type best struct {
		ex    *ExceededError
		state string
		rule  Limit
	}
	chosen := map[string]best{}
	consider := func(ex *ExceededError, rule Limit, state string) {
		cur, ok := chosen[ex.Dimension]
		severity := func(st string, hard bool) int {
			switch st {
			case "exceeded":
				if hard {
					return 3
				}
				return 2
			case "soft":
				return 1
			}
			return 0
		}
		if !ok || severity(state, ex.Hard) > severity(cur.state, cur.ex != nil && cur.ex.Hard) ||
			(severity(state, ex.Hard) == severity(cur.state, cur.ex != nil && cur.ex.Hard) && ratio(ex) > ratio(cur.ex)) {
			chosen[ex.Dimension] = best{ex: ex, state: state, rule: rule}
		}
	}
	for _, level := range chain {
		policy, _, err := s.getPolicyCached(ctx, level)
		if err != nil {
			return resp, err
		}
		if len(policy.Limits) == 0 {
			continue
		}
		led, _, _, err := s.store.GetLedger(ctx, level)
		if err != nil {
			return resp, err
		}
		for _, rule := range policy.Limits {
			gauge := IsGauge(rule.Dimension)
			used := bucketUsed(&led, rule.Dimension, rule.Window, now, gauge)
			ex := &ExceededError{
				Dimension: rule.Dimension,
				Limit:     rule.Limit,
				Used:      used,
				Window:    rule.Window,
				ResetAt:   ResetAt(rule.Window, now),
				Overage:   rule.Overage,
				Action:    ActionFor(rule.Dimension),
				Subject:   subject.String(),
				Level:     level.String(),
				Hard:      rule.Hard(),
			}
			state := "ok"
			if used >= rule.Limit {
				state = "exceeded"
			} else if rule.SoftPct > 0 && used*100 >= rule.Limit*int64(rule.SoftPct) {
				state = "soft"
			}
			consider(ex, rule, state)
			if state != "ok" {
				resp.Degraded = append(resp.Degraded, DegradedState{Dimension: rule.Dimension, Level: level.String(), State: state, Overage: rule.Overage, Used: used, Limit: rule.Limit})
			}
		}
	}
	for dim, b := range chosen {
		remaining := b.ex.Limit - b.ex.Used
		if remaining < 0 {
			remaining = 0
		}
		ds := DimensionStatus{
			Used:      b.ex.Used,
			Limit:     b.ex.Limit,
			Remaining: remaining,
			Window:    b.ex.Window,
			ResetAt:   b.ex.ResetAt,
			SoftPct:   b.rule.SoftPct,
			Overage:   b.rule.Overage,
			State:     b.state,
			Level:     b.ex.Level,
		}
		resp.Dimensions[dim] = ds
	}
	sort.Slice(resp.Degraded, func(i, j int) bool {
		if resp.Degraded[i].Dimension == resp.Degraded[j].Dimension {
			return resp.Degraded[i].Level < resp.Degraded[j].Level
		}
		return resp.Degraded[i].Dimension < resp.Degraded[j].Dimension
	})
	return resp, nil
}

// GetPolicy returns the stored policy for subject (empty limits when none).
func (s *Service) GetPolicy(ctx context.Context, subject Subject) (Policy, error) {
	if !subject.Valid() {
		return Policy{}, fmt.Errorf("invalid subject")
	}
	p, _, exists, err := s.store.GetPolicy(ctx, subject)
	if err != nil {
		return Policy{}, err
	}
	if !exists {
		return Policy{Subject: subject, Limits: []Limit{}}, nil
	}
	if p.Limits == nil {
		p.Limits = []Limit{}
	}
	return p, nil
}

// PutPolicy creates or replaces the policy for subject. expectedRevision must
// equal the current revision (0 when the policy does not exist yet).
func (s *Service) PutPolicy(ctx context.Context, subject Subject, limits []Limit, expectedRevision int64, actor, role string) (Policy, error) {
	if !subject.Valid() {
		return Policy{}, fmt.Errorf("invalid subject")
	}
	normalized, err := NormalizeLimits(limits)
	if err != nil {
		return Policy{}, err
	}
	current, etag, exists, err := s.store.GetPolicy(ctx, subject)
	if err != nil {
		return Policy{}, err
	}
	currentRevision := int64(0)
	if exists {
		currentRevision = current.Revision
	}
	if expectedRevision != currentRevision {
		return Policy{}, fmt.Errorf("%w: policy revision is %d", ErrConflict, currentRevision)
	}
	next := Policy{
		Subject:   subject,
		Revision:  currentRevision + 1,
		UpdatedAt: s.now().UTC().Format(time.RFC3339),
		UpdatedBy: actor,
		Limits:    normalized,
	}
	if err := s.store.PutPolicy(ctx, subject, next, etag, exists); err != nil {
		if errors.Is(err, ErrConflict) {
			return Policy{}, fmt.Errorf("%w: policy changed concurrently", ErrConflict)
		}
		return Policy{}, err
	}
	s.invalidatePolicy(subject)
	var dims []string
	for _, l := range normalized {
		dims = append(dims, fmt.Sprintf("%s@%s=%d/%s", l.Dimension, l.Window, l.Limit, l.Overage))
	}
	s.auditEvent(ctx, actor, role, "quota_policy_update", subject, fmt.Sprintf("revision=%d limits=%d %s", next.Revision, len(normalized), strings.Join(dims, ",")))
	return next, nil
}

// UsageQuery selects usage events or an aggregate.
type UsageQuery struct {
	Subject   *Subject
	Team      string
	Dimension string
	From      time.Time
	To        time.Time
	Window    string
	GroupBy   string
	Cursor    string
	Limit     int
}

// UsageGroup is one aggregate bucket.
type UsageGroup struct {
	Key      string `json:"key"`
	Quantity int64  `json:"quantity"`
	Count    int    `json:"count"`
}

// UsageTotals is the filtered total across all matching events.
type UsageTotals struct {
	Quantity int64 `json:"quantity"`
	Count    int   `json:"count"`
}

// UsageResult is the response of GET /api/v1/usage.
type UsageResult struct {
	Events []UsageEvent `json:"events,omitempty"`
	Groups []UsageGroup `json:"groups,omitempty"`
	Totals UsageTotals  `json:"totals"`
	Cursor string       `json:"cursor,omitempty"`
	From   string       `json:"from"`
	To     string       `json:"to"`
}

type usageCursor struct {
	TS string `json:"ts"`
	ID string `json:"id"`
}

// ListUsage queries the durable usage events with filtering, aggregation and
// keyset pagination.
func (s *Service) ListUsage(ctx context.Context, q UsageQuery) (UsageResult, error) {
	res := UsageResult{From: q.From.UTC().Format(time.RFC3339), To: q.To.UTC().Format(time.RFC3339)}
	if !s.Enabled() {
		return res, nil
	}
	now := s.now()
	if q.To.IsZero() {
		q.To = now
	}
	if q.From.IsZero() {
		q.From = q.To.AddDate(0, 0, -7)
	}
	if q.From.After(q.To) {
		return res, fmt.Errorf("from must not be after to")
	}
	if q.To.Sub(q.From) > 366*24*time.Hour {
		return res, fmt.Errorf("time range must not exceed 366 days")
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Limit > 200 {
		q.Limit = 200
	}
	if q.Window != "" {
		switch q.Window {
		case WindowHour, WindowDay, WindowMonth:
		default:
			return res, fmt.Errorf("window must be hour, day or month")
		}
	}
	if q.GroupBy != "" {
		switch q.GroupBy {
		case "subject", "dimension", "source", "team", "day", "hour", "month":
		default:
			return res, fmt.Errorf("unsupported groupBy %q", q.GroupBy)
		}
	}
	res.From, res.To = q.From.UTC().Format(time.RFC3339), q.To.UTC().Format(time.RFC3339)
	events, err := s.store.ListEvents(ctx, q.From, q.To)
	if err != nil {
		return res, err
	}
	filtered := events[:0]
	for _, ev := range events {
		if q.Subject != nil && ev.Subject != *q.Subject {
			continue
		}
		if q.Team != "" && ev.Team != q.Team && !(ev.Subject.Kind == KindTeam && ev.Subject.Name == q.Team) && !(ev.Subject.Kind == KindOrg) {
			continue
		}
		if q.Dimension != "" && ev.Dimension != q.Dimension {
			continue
		}
		filtered = append(filtered, ev)
	}
	for _, ev := range filtered {
		res.Totals.Quantity += ev.Quantity
		res.Totals.Count++
	}
	if q.GroupBy == "" && q.Window == "" {
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].TS.Equal(filtered[j].TS) {
				return filtered[i].ID < filtered[j].ID
			}
			return filtered[i].TS.Before(filtered[j].TS)
		})
		start := 0
		if q.Cursor != "" {
			raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
			if err != nil {
				return res, fmt.Errorf("invalid cursor")
			}
			var cur usageCursor
			if json.Unmarshal(raw, &cur) != nil {
				return res, fmt.Errorf("invalid cursor")
			}
			t, err := time.Parse(time.RFC3339Nano, cur.TS)
			if err != nil {
				return res, fmt.Errorf("invalid cursor")
			}
			for start < len(filtered) {
				ev := filtered[start]
				if ev.TS.After(t) || (ev.TS.Equal(t) && ev.ID > cur.ID) {
					break
				}
				start++
			}
		}
		end := start + q.Limit
		if end > len(filtered) {
			end = len(filtered)
		}
		page := filtered[start:end]
		res.Events = page
		if res.Events == nil {
			res.Events = []UsageEvent{}
		}
		if end < len(filtered) && len(page) > 0 {
			last := page[len(page)-1]
			raw, _ := json.Marshal(usageCursor{TS: last.TS.UTC().Format(time.RFC3339Nano), ID: last.ID})
			res.Cursor = base64.RawURLEncoding.EncodeToString(raw)
		}
		return res, nil
	}
	// Aggregation.
	totals := map[string]*UsageGroup{}
	for _, ev := range filtered {
		key := aggregateKey(ev, q.GroupBy, q.Window)
		g := totals[key]
		if g == nil {
			g = &UsageGroup{Key: key}
			totals[key] = g
		}
		g.Quantity += ev.Quantity
		g.Count++
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	start := 0
	if q.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil {
			return res, fmt.Errorf("invalid cursor")
		}
		start = sort.SearchStrings(keys, string(raw))
		if start < len(keys) && keys[start] == string(raw) {
			start++
		}
	}
	end := start + q.Limit
	if end > len(keys) {
		end = len(keys)
	}
	res.Groups = []UsageGroup{}
	for _, k := range keys[start:end] {
		res.Groups = append(res.Groups, *totals[k])
	}
	if end < len(keys) && end > start {
		res.Cursor = base64.RawURLEncoding.EncodeToString([]byte(keys[end-1]))
	}
	return res, nil
}

func aggregateKey(ev UsageEvent, groupBy, window string) string {
	var key string
	switch groupBy {
	case "subject":
		key = ev.Subject.String()
	case "dimension":
		key = ev.Dimension
	case "source":
		key = ev.Source
	case "team":
		key = ev.Team
	case "day":
		key = ev.TS.UTC().Format("2006-01-02")
	case "hour":
		key = ev.TS.UTC().Format("2006-01-02T15")
	case "month":
		key = ev.TS.UTC().Format("2006-01")
	}
	w := window
	if w == "" && (groupBy == "day" || groupBy == "hour" || groupBy == "month") {
		w = groupBy
	}
	if w != "" {
		part := PeriodKey(w, ev.TS)
		if key == "" {
			key = part
		} else {
			key += "|" + part
		}
	}
	if key == "" {
		key = "all"
	}
	return key
}

// ReconcileResult summarizes a reconcile pass.
type ReconcileResult struct {
	LedgersScanned     int    `json:"ledgersScanned"`
	PurgedReservations int    `json:"purgedReservations"`
	At                 string `json:"at"`
}

// Reconcile purges expired reservations from ledgers so leaked holds (crashed
// dispatches, missed releases) stop counting against limits.
func (s *Service) Reconcile(ctx context.Context, actor, role string) (ReconcileResult, error) {
	res := ReconcileResult{At: s.now().UTC().Format(time.RFC3339)}
	if !s.Enabled() {
		return res, nil
	}
	subjects, err := s.store.ListLedgers(ctx)
	if err != nil {
		return res, err
	}
	now := s.now()
	for _, subject := range subjects {
		res.LedgersScanned++
		subject := subject
		purged := map[string]bool{}
		err := s.mutateLedger(ctx, subject, func(led *Ledger) error {
			for key, b := range led.Buckets {
				if b == nil || len(b.Reservations) == 0 {
					continue
				}
				for token, r := range b.Reservations {
					if !r.ExpiresAt.IsZero() && r.ExpiresAt.Before(now) {
						delete(b.Reservations, token)
						purged[token] = true
					}
				}
				if b.Used == 0 && len(b.Reservations) == 0 {
					delete(led.Buckets, key)
				}
			}
			return nil
		})
		if err != nil {
			return res, err
		}
		res.PurgedReservations += len(purged)
	}
	s.auditEvent(ctx, actor, role, "usage_reconcile", s.org(), fmt.Sprintf("ledgers=%d purgedReservations=%d", res.LedgersScanned, res.PurgedReservations))
	return res, nil
}
