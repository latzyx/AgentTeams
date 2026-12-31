// Package quota implements the unified quota and usage foundation: quota
// policies per subject (Org -> Team -> concrete subject with strictest-wins
// inheritance), durable usage metering, reservation-based enforcement and
// query APIs. The feature is gated by AGENTTEAMS_QUOTA_ENABLED (default off)
// so existing deployments keep their behaviour untouched until an
// administrator opts in.
package quota

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Subject kinds. Org is the deployment-wide top level (the organization).
const (
	KindOrg       = "Org"
	KindTeam      = "Team"
	KindHuman     = "Human"
	KindWorker    = "Worker"
	KindEndpoint  = "Endpoint"
	KindIMChannel = "IMChannel"
)

// Dimension identifiers (first batch). The list is closed: a policy naming an
// unknown dimension is rejected so typos cannot silently disable a limit.
const (
	DimActiveMainTasks     = "concurrency.activeMainTasks"
	DimActiveWorkers       = "concurrency.activeWorkers"
	DimEndpointRequests    = "concurrency.endpointRequests"
	DimLLMInFlight         = "concurrency.llmInFlight"
	DimTokens              = "usage.tokens"
	DimLLMRequests         = "usage.llmRequests"
	DimToolCalls           = "usage.toolCalls"
	DimEndpointInvocations = "usage.endpointInvocations"
	DimIMMessages          = "usage.imMessages"
	DimAgents              = "resources.agents"
	DimTeams               = "resources.teams"
	DimSeats               = "resources.seats"
	DimStorageBytes        = "storage.bytes"
	DimHumanWorkspaceBytes = "storage.humanWorkspaceBytes"
	DimTeamSharedBytes     = "storage.teamSharedBytes"
	DimTaskArtifactsBytes  = "storage.taskArtifactsBytes"
	DimAPIRateRequests     = "rate.apiRequests"
)

const (
	WindowTotal  = "total"
	WindowMinute = "minute"
	WindowHour   = "hour"
	WindowDay    = "day"
	WindowMonth  = "month"
)

const (
	OverageWarn     = "warn"
	OverageThrottle = "throttle"
	OveragePause    = "pause"
	OverageBlock    = "block"
	OverageDegrade  = "degrade"
)

// dimensionKinds classifies each known dimension. Gauge dimensions count
// currently held reservations (concurrency, resource counts); counter
// dimensions accumulate committed usage over a time window.
var dimensionKinds = map[string]bool{
	// dimension -> isGauge
	DimActiveMainTasks:     true,
	DimActiveWorkers:       true,
	DimEndpointRequests:    true,
	DimLLMInFlight:         true,
	DimAgents:              true,
	DimTeams:               true,
	DimSeats:               true,
	DimTokens:              false,
	DimLLMRequests:         false,
	DimToolCalls:           false,
	DimEndpointInvocations: false,
	DimIMMessages:          false,
	DimStorageBytes:        false,
	DimHumanWorkspaceBytes: false,
	DimTeamSharedBytes:     false,
	DimTaskArtifactsBytes:  false,
	DimAPIRateRequests:     false,
}

// KnownDimension reports whether dim is a supported quota dimension.
func KnownDimension(dim string) bool {
	_, ok := dimensionKinds[dim]
	return ok
}

// IsGauge reports whether dim tracks active reservations rather than additive
// usage. Unknown dimensions are treated as counters.
func IsGauge(dim string) bool { return dimensionKinds[dim] }

// counterWindows are the window buckets maintained for every counter
// dimension so a policy added later sees already-recorded usage.
var counterWindows = []string{WindowMinute, WindowHour, WindowDay, WindowMonth, WindowTotal}

// Subject identifies the entity a policy or usage record belongs to.
type Subject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// String renders "Kind/name".
func (s Subject) String() string { return s.Kind + "/" + s.Name }

// Valid reports whether the subject is well-formed.
func (s Subject) Valid() bool {
	if s.Name == "" || len(s.Name) > 253 || strings.ContainsAny(s.Name, "/\\\x00") {
		return false
	}
	switch s.Kind {
	case KindOrg, KindTeam, KindHuman, KindWorker, KindEndpoint, KindIMChannel:
		return true
	}
	return false
}

// ParseSubject parses "Kind/name". Kinds are matched case-insensitively and
// normalized to their canonical spelling.
func ParseSubject(raw string) (Subject, error) {
	raw = strings.TrimSpace(raw)
	kind, name, ok := strings.Cut(raw, "/")
	if !ok {
		return Subject{}, fmt.Errorf("subject must be formatted as Kind/name")
	}
	canonical, ok := canonicalKind(kind)
	if !ok || name == "" {
		return Subject{}, fmt.Errorf("invalid subject %q", raw)
	}
	s := Subject{Kind: canonical, Name: name}
	if !s.Valid() {
		return Subject{}, fmt.Errorf("invalid subject %q", raw)
	}
	return s, nil
}

func canonicalKind(kind string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "org", "organization":
		return KindOrg, true
	case "team":
		return KindTeam, true
	case "human", "user":
		return KindHuman, true
	case "worker", "agent":
		return KindWorker, true
	case "endpoint":
		return KindEndpoint, true
	case "imchannel", "im", "channel":
		return KindIMChannel, true
	}
	return "", false
}

// Limit is one quota rule inside a policy.
type Limit struct {
	Dimension string `json:"dimension"`
	Limit     int64  `json:"limit"`
	Window    string `json:"window"`
	SoftPct   int    `json:"softPct,omitempty"`
	Overage   string `json:"overage"`
	// Burst is reserved for future short-burst limits; it is validated and
	// stored so policies carry the field, but not enforced in P0.
	Burst int64 `json:"burst,omitempty"`
}

// Normalize fills defaults and validates the rule. A nil error means the rule
// is acceptable.
func (l *Limit) Normalize() error {
	if !KnownDimension(l.Dimension) {
		return fmt.Errorf("unknown quota dimension %q", l.Dimension)
	}
	if l.Limit <= 0 {
		return fmt.Errorf("limit must be a positive integer")
	}
	if l.Window == "" {
		if IsGauge(l.Dimension) || strings.HasPrefix(l.Dimension, "storage.") {
			l.Window = WindowTotal
		} else {
			l.Window = WindowMonth
		}
	}
	switch l.Window {
	case WindowTotal, WindowMinute, WindowHour, WindowDay, WindowMonth:
	default:
		return fmt.Errorf("unknown quota window %q", l.Window)
	}
	if IsGauge(l.Dimension) && l.Window != WindowTotal && l.Window != WindowMinute && l.Window != WindowHour && l.Window != WindowDay && l.Window != WindowMonth {
		return fmt.Errorf("invalid window")
	}
	if l.Overage == "" {
		l.Overage = OverageWarn
	}
	switch l.Overage {
	case OverageWarn, OverageThrottle, OveragePause, OverageBlock, OverageDegrade:
	default:
		return fmt.Errorf("unknown overage action %q", l.Overage)
	}
	if l.SoftPct < 0 || l.SoftPct > 100 {
		return fmt.Errorf("softPct must be between 0 and 100")
	}
	if l.Burst < 0 {
		return fmt.Errorf("burst must not be negative")
	}
	return nil
}

// Hard reports whether the overage action blocks/delays new work. warn and
// degrade (observe-only in P0) never reject a request.
func (l Limit) Hard() bool {
	return l.Overage == OverageThrottle || l.Overage == OveragePause || l.Overage == OverageBlock
}

// Policy is the persisted quota policy for one subject.
type Policy struct {
	Subject   Subject `json:"subject"`
	Revision  int64   `json:"revision"`
	UpdatedAt string  `json:"updatedAt,omitempty"`
	UpdatedBy string  `json:"updatedBy,omitempty"`
	Limits    []Limit `json:"limits"`
}

// NormalizeLimits validates and normalizes a copy of limits.
func NormalizeLimits(limits []Limit) ([]Limit, error) {
	out := make([]Limit, len(limits))
	seen := map[string]bool{}
	for i, l := range limits {
		if err := l.Normalize(); err != nil {
			return nil, err
		}
		key := l.Dimension + "@" + l.Window
		if seen[key] {
			return nil, fmt.Errorf("duplicate limit for dimension %s window %s", l.Dimension, l.Window)
		}
		seen[key] = true
		out[i] = l
	}
	return out, nil
}

// Reservation is one in-flight hold on quota.
type Reservation struct {
	Quantity  int64     `json:"quantity"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Bucket is the ledger state for one (dimension, window, period) slice.
type Bucket struct {
	Used         int64                  `json:"used,omitempty"`
	Reservations map[string]Reservation `json:"reservations,omitempty"`
}

// Total returns used plus reserved quantity.
func (b *Bucket) Total() int64 {
	if b == nil {
		return 0
	}
	total := b.Used
	for _, r := range b.Reservations {
		total += r.Quantity
	}
	return total
}

// Active returns the reserved quantity only (gauge dimensions).
func (b *Bucket) Active() int64 {
	if b == nil {
		return 0
	}
	var total int64
	for _, r := range b.Reservations {
		total += r.Quantity
	}
	return total
}

// Ledger is the durable per-subject usage state. It is stored as one object
// per subject and updated with ETag conditional writes so concurrent
// controller replicas cannot both admit work past a limit.
type Ledger struct {
	Revision int64              `json:"revision"`
	Buckets  map[string]*Bucket `json:"buckets"`
}

// BucketKey builds the ledger key for (dimension, window, period).
func BucketKey(dimension, window, period string) string {
	return dimension + "@" + window + "@" + period
}

// PeriodKey returns the period key for t under window.
func PeriodKey(window string, t time.Time) string {
	t = t.UTC()
	switch window {
	case WindowMinute:
		return t.Format("2006-01-02T15:04")
	case WindowHour:
		return t.Format("2006-01-02T15")
	case WindowDay:
		return t.Format("2006-01-02")
	case WindowMonth:
		return t.Format("2006-01")
	case WindowTotal:
		return "total"
	}
	return "total"
}

// ResetAt returns the RFC3339 instant when the window resets, or "" for the
// non-resetting total window.
func ResetAt(window string, t time.Time) string {
	t = t.UTC()
	switch window {
	case WindowMinute:
		return t.Truncate(time.Minute).Add(time.Minute).Format(time.RFC3339)
	case WindowHour:
		return t.Truncate(time.Hour).Add(time.Hour).Format(time.RFC3339)
	case WindowDay:
		y, m, d := t.Date()
		return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	case WindowMonth:
		y, m, _ := t.Date()
		return time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	}
	return ""
}

// ScopeError signals a failed conditional write that exhausted its retry
// budget, or a storage backend that cannot provide conditional writes. The
// API answers 503 (fail closed) rather than admitting work it cannot count.
var ErrUnavailable = errors.New("quota storage unavailable")

// ErrConflict signals an optimistic-concurrency mismatch (policy revision or
// ledger ETag lost a race).
var ErrConflict = errors.New("quota conflict")

// ErrDuplicateEvent is returned internally when a usage event id already
// exists (idempotent metering).
var ErrDuplicateEvent = errors.New("duplicate usage event")

// ExceededError describes a limit crossing. Hard errors reject the operation;
// non-hard errors are advisory (overage=warn) and accompany a successful
// result so callers can notify/log.
type ExceededError struct {
	Dimension string `json:"dimension"`
	Limit     int64  `json:"limit"`
	Used      int64  `json:"used"`
	Window    string `json:"window"`
	ResetAt   string `json:"resetAt"`
	Overage   string `json:"overage"`
	Action    string `json:"action"`
	Subject   string `json:"subject"`
	Level     string `json:"level,omitempty"`
	Hard      bool   `json:"hard"`
	Message   string `json:"message"`
}

func (e *ExceededError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// ActionFor maps a dimension + overage to the operator-facing recovery hint.
func ActionFor(dim string) string {
	switch {
	case strings.HasPrefix(dim, "storage."):
		return "cleanup"
	case strings.HasPrefix(dim, "resources."), strings.HasPrefix(dim, "usage."):
		return "upgrade"
	default:
		return "contact_admin"
	}
}

func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("q-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// NewEventID returns a random usage event id.
func NewEventID() string { return "evt-" + newToken() }

// UsageEvent is one metered quantity. Events are immutable and stored one
// object per event, keyed by UTC day and event id, which makes metering
// idempotent across retries and replicas.
type UsageEvent struct {
	ID        string    `json:"id"`
	TS        time.Time `json:"ts"`
	Subject   Subject   `json:"subject"`
	Team      string    `json:"team,omitempty"`
	Dimension string    `json:"dimension"`
	Quantity  int64     `json:"quantity"`
	Source    string    `json:"source"`
	Ref       string    `json:"ref,omitempty"`
	Actor     string    `json:"actor,omitempty"`
}

// LedgerRef is the durable record that lets an operation release a lease it
// acquired earlier by a stable reference (for example a Task id).
type LeaseRef struct {
	Ref       string    `json:"ref"`
	Token     string    `json:"token"`
	Chain     []Subject `json:"chain"`
	Keys      []string  `json:"keys"`
	Counter   bool      `json:"counter"`
	ExpiresAt time.Time `json:"expiresAt"`
}

const (
	policyPrefix   = "quota/policies/"
	ledgerPrefix   = "quota/ledgers/"
	eventPrefix    = "quota/events/"
	leaseRefPrefix = "quota/lease-refs/"
)
