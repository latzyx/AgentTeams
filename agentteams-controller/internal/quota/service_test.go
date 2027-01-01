package quota

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func testService(t *testing.T, store Store) *Service {
	t.Helper()
	cfg := Config{Enabled: true, Org: "default", ReservationTTL: time.Hour, PolicyCacheTTL: 0}
	return NewService(cfg, store, nil)
}

func putPolicy(t *testing.T, s *Service, subject Subject, revision int64, limits ...Limit) Policy {
	t.Helper()
	p, err := s.PutPolicy(context.Background(), subject, limits, revision, "admin", "admin")
	if err != nil {
		t.Fatalf("PutPolicy(%s): %v", subject, err)
	}
	return p
}

func TestPolicyValidation(t *testing.T) {
	s := testService(t, NewMemoryStore())
	team := Subject{Kind: KindTeam, Name: "alpha"}
	bad := []Limit{
		{Dimension: "nope.dim", Limit: 1},
		{Dimension: DimTokens, Limit: 0},
		{Dimension: DimTokens, Limit: 10, Window: "century"},
		{Dimension: DimTokens, Limit: 10, Overage: "explode"},
		{Dimension: DimTokens, Limit: 10, SoftPct: 101},
	}
	for _, l := range bad {
		if _, err := s.PutPolicy(context.Background(), team, []Limit{l}, 0, "admin", "admin"); err == nil {
			t.Fatalf("expected validation error for %+v", l)
		}
	}
	p := putPolicy(t, s, team, 0, Limit{Dimension: DimTokens, Limit: 100})
	if p.Revision != 1 || p.Limits[0].Window != WindowMonth || p.Limits[0].Overage != OverageWarn {
		t.Fatalf("defaults not applied: %+v", p)
	}
	if _, err := s.PutPolicy(context.Background(), team, []Limit{{Dimension: DimTokens, Limit: 200}}, 0, "admin", "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected revision conflict, got %v", err)
	}
	p2 := putPolicy(t, s, team, 1, Limit{Dimension: DimTokens, Limit: 200, Overage: OverageThrottle})
	if p2.Revision != 2 {
		t.Fatalf("revision = %d, want 2", p2.Revision)
	}
}

func TestInheritanceStrictestWins(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	org := Subject{Kind: KindOrg, Name: "default"}
	team := Subject{Kind: KindTeam, Name: "alpha"}
	human := Subject{Kind: KindHuman, Name: "alice"}
	// Org allows 1000 tokens (warn), Team allows 100 (throttle), Human allows 500 (block).
	putPolicy(t, s, org, 0, Limit{Dimension: DimTokens, Limit: 1000, Window: WindowMonth, Overage: OverageWarn})
	putPolicy(t, s, team, 0, Limit{Dimension: DimTokens, Limit: 100, Window: WindowMonth, Overage: OverageThrottle})
	putPolicy(t, s, human, 0, Limit{Dimension: DimTokens, Limit: 500, Window: WindowMonth, Overage: OverageBlock})

	// Record 90 tokens as the human; the Team bucket is the strictest (90/100).
	if _, _, err := s.Record(ctx, RecordRequest{Subject: human, Team: "alpha", Dimension: DimTokens, Quantity: 90}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	st, err := s.Status(ctx, human, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	ds := st.Dimensions[DimTokens]
	if ds.Used != 90 || ds.Limit != 100 || ds.Level != team.String() || ds.Overage != OverageThrottle || ds.State != "ok" {
		t.Fatalf("unexpected binding: %+v", ds)
	}
	// Another 20 tokens as the human (total 110): Team hard limit blocks at
	// Acquire even though Human/Org still have headroom.
	lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: human, Team: "alpha", Dimension: DimTokens, Quantity: 20})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if lease != nil || ex == nil || !ex.Hard || ex.Dimension != DimTokens || ex.Limit != 100 || ex.Used != 90 || ex.Level != team.String() {
		t.Fatalf("expected hard team denial, lease=%v ex=%+v", lease, ex)
	}
	if ex.Action != "upgrade" || ex.Window != WindowMonth || ex.ResetAt == "" {
		t.Fatalf("denial missing contract fields: %+v", ex)
	}
	// 10 more tokens as another team member still fits in the Team limit.
	if lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: Subject{Kind: KindHuman, Name: "bob"}, Team: "alpha", Dimension: DimTokens, Quantity: 10}); err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("expected admission, lease=%v ex=%+v err=%v", lease, ex, err)
	}
}

func TestConcurrentAcquireNeverOversubscribes(t *testing.T) {
	ctx := context.Background()
	fake := ossfake.NewMemory()
	store := NewOSSStore(fake)
	// Two independent controller replicas share the same object storage.
	s1 := testService(t, store)
	s2 := testService(t, store)
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s2, team, 0, Limit{Dimension: DimActiveMainTasks, Limit: 5, Window: WindowTotal, Overage: OverageThrottle})

	var acquired atomic.Int64
	var denied atomic.Int64
	var other atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			svc := s1
			if i%2 == 1 {
				svc = s2
			}
			lease, ex, err := svc.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimActiveMainTasks, Quantity: 1, Ref: fmt.Sprintf("task:t%d", i)})
			switch {
			case err != nil:
				other.Add(1)
			case ex != nil && ex.Hard:
				denied.Add(1)
			case lease != nil:
				acquired.Add(1)
			default:
				other.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if other.Load() != 0 {
		t.Fatalf("unexpected errors or admissions: %d", other.Load())
	}
	if acquired.Load() != 5 || denied.Load() != 95 {
		t.Fatalf("acquired=%d denied=%d, want 5/95", acquired.Load(), denied.Load())
	}
	st, err := s1.Status(ctx, team, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got := st.Dimensions[DimActiveMainTasks].Used; got != 5 {
		t.Fatalf("used=%d, want 5", got)
	}
}

func TestConcurrentAcquireCommitNeverExceedsBudget(t *testing.T) {
	ctx := context.Background()
	fake := ossfake.NewMemory()
	store := NewOSSStore(fake)
	s1 := testService(t, store)
	s2 := testService(t, store)
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s2, team, 0, Limit{Dimension: DimTokens, Limit: 10, Window: WindowMonth, Overage: OverageBlock})
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			svc := s1
			if i%2 == 1 {
				svc = s2
			}
			// Acquire-and-commit is the enforcement path: 100 writers contend
			// for a budget of 10 tokens.
			lease, ex, err := svc.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimTokens, Quantity: 1, Ref: fmt.Sprintf("unit:%d", i)})
			if err != nil || (ex != nil && ex.Hard) || lease == nil {
				return
			}
			if err := lease.Commit(ctx); err != nil {
				return
			}
			accepted.Add(1)
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 10 {
		t.Fatalf("accepted=%d, want exactly 10", accepted.Load())
	}
	st, err := s1.Status(ctx, team, "alpha")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if used := st.Dimensions[DimTokens].Used; used != 10 {
		t.Fatalf("used=%d, want 10", used)
	}
}

func TestRecordIdempotentAndPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	fake := ossfake.NewMemory()
	store := NewOSSStore(fake)
	s := testService(t, store)
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s, team, 0, Limit{Dimension: DimTokens, Limit: 1000, Window: WindowMonth})

	created, _, err := s.Record(ctx, RecordRequest{EventID: "evt-1", Subject: team, Dimension: DimTokens, Quantity: 250, Source: "gateway"})
	if err != nil || !created {
		t.Fatalf("first record created=%v err=%v", created, err)
	}
	created, _, err = s.Record(ctx, RecordRequest{EventID: "evt-1", Subject: team, Dimension: DimTokens, Quantity: 250, Source: "gateway"})
	if err != nil || created {
		t.Fatalf("duplicate record created=%v err=%v", created, err)
	}

	// New service instance on the same storage simulates a controller restart.
	restarted := testService(t, NewOSSStore(fake))
	st, err := restarted.Status(ctx, team, "alpha")
	if err != nil {
		t.Fatalf("Status after restart: %v", err)
	}
	if got := st.Dimensions[DimTokens].Used; got != 250 {
		t.Fatalf("used after restart=%d, want 250", got)
	}
	usage, err := restarted.ListUsage(ctx, UsageQuery{Subject: &team, Dimension: DimTokens})
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if usage.Totals.Quantity != 250 || usage.Totals.Count != 1 || len(usage.Events) != 1 {
		t.Fatalf("usage=%+v", usage)
	}
}

func TestWarnOverageAllowsAndAudits(t *testing.T) {
	ctx := context.Background()
	fake := ossfake.NewMemory()
	auditClient := audit.NewClient(fake)
	store := NewMemoryStore()
	s := NewService(Config{Enabled: true, Org: "default", ReservationTTL: time.Hour}, store, auditClient)
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s, team, 0, Limit{Dimension: DimTokens, Limit: 100, Window: WindowMonth, SoftPct: 80, Overage: OverageWarn})

	lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimTokens, Quantity: 85})
	if err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("acquire under limit: lease=%v ex=%+v err=%v", lease, ex, err)
	}
	if err := lease.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	st, _ := s.Status(ctx, team, "alpha")
	if st.Dimensions[DimTokens].State != "soft" || len(st.Degraded) != 1 {
		t.Fatalf("expected soft state, got %+v", st)
	}
	// Acquiring past the soft threshold records a quota_degrade audit event.
	lease2, ex2, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimTokens, Quantity: 5})
	if err != nil || lease2 == nil || (ex2 != nil && ex2.Hard) {
		t.Fatalf("soft overage should proceed: lease=%v ex=%+v err=%v", lease2, ex2, err)
	}
	events, err := audit.NewQuery(fake).List(ctx, audit.QueryOptions{Kind: "quota_degrade", Limit: 10})
	if err != nil || len(events.Events) == 0 {
		t.Fatalf("expected quota_degrade audit event, events=%+v err=%v", events, err)
	}
	// Overage=warn admits a request past the limit with a non-hard advisory.
	lease3, ex3, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimTokens, Quantity: 30})
	if err != nil || lease3 == nil || ex3 == nil || ex3.Hard {
		t.Fatalf("warn overage should proceed: lease=%v ex=%+v err=%v", lease3, ex3, err)
	}
}

func TestFailClosedOnStorageFailure(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	s := testService(t, store)
	putPolicy(t, s, Subject{Kind: KindTeam, Name: "alpha"}, 0, Limit{Dimension: DimTokens, Limit: 100})
	store.FailWrites = true
	lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: Subject{Kind: KindTeam, Name: "alpha"}, Dimension: DimTokens, Quantity: 1})
	if !errors.Is(err, ErrUnavailable) || lease != nil || ex != nil {
		t.Fatalf("expected ErrUnavailable fail-closed, lease=%v ex=%v err=%v", lease, ex, err)
	}
}

func TestUsageQueryGroupingPagination(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	s.SetNow(func() time.Time { return base })
	for i := 0; i < 5; i++ {
		if _, _, err := s.Record(ctx, RecordRequest{
			EventID:   fmt.Sprintf("e%d", i),
			TS:        base.Add(time.Duration(i) * time.Hour),
			Subject:   Subject{Kind: KindHuman, Name: fmt.Sprintf("u%d", i%2)},
			Team:      "alpha",
			Dimension: DimTokens,
			Quantity:  int64(i + 1),
			Source:    "langfuse",
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	// Event pagination.
	page, err := s.ListUsage(ctx, UsageQuery{Team: "alpha", Dimension: DimTokens, From: base.Add(-time.Hour), To: base.Add(24 * time.Hour), Limit: 2})
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(page.Events) != 2 || page.Cursor == "" || page.Totals.Quantity != 15 || page.Totals.Count != 5 {
		t.Fatalf("first page=%+v", page)
	}
	page2, err := s.ListUsage(ctx, UsageQuery{Team: "alpha", Dimension: DimTokens, From: base.Add(-time.Hour), To: base.Add(24 * time.Hour), Limit: 10, Cursor: page.Cursor})
	if err != nil || len(page2.Events) != 3 || page2.Cursor != "" {
		t.Fatalf("second page=%+v err=%v", page2, err)
	}
	// Grouped aggregation.
	grouped, err := s.ListUsage(ctx, UsageQuery{Team: "alpha", Dimension: DimTokens, From: base.Add(-time.Hour), To: base.Add(24 * time.Hour), GroupBy: "subject"})
	if err != nil || len(grouped.Groups) != 2 {
		t.Fatalf("grouped=%+v err=%v", grouped, err)
	}
	if grouped.Totals.Quantity != 15 {
		t.Fatalf("totals=%+v", grouped.Totals)
	}
}

func TestReconcilePurgesExpiredReservations(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	s.SetNow(func() time.Time { return now })
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s, team, 0, Limit{Dimension: DimActiveMainTasks, Limit: 2, Overage: OverageThrottle})
	lease, _, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimActiveMainTasks, Quantity: 1, TTL: time.Minute})
	if err != nil || lease == nil {
		t.Fatalf("Acquire: %v", err)
	}
	// Expire the reservation by advancing the clock.
	now = now.Add(2 * time.Minute)
	s.SetNow(func() time.Time { return now })
	res, err := s.Reconcile(ctx, "admin", "admin")
	if err != nil || res.PurgedReservations != 2 {
		t.Fatalf("Reconcile=%+v err=%v", res, err)
	}
	st, _ := s.Status(ctx, team, "alpha")
	if st.Dimensions[DimActiveMainTasks].Used != 0 {
		t.Fatalf("expected reservation purged, got %+v", st.Dimensions[DimActiveMainTasks])
	}
}

func TestReleaseRefReleasesKeepRefLease(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s, team, 0, Limit{Dimension: DimActiveMainTasks, Limit: 1, Overage: OverageThrottle})
	lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimActiveMainTasks, Quantity: 1, Ref: "task:t1", KeepRef: true})
	if err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("Acquire: lease=%v ex=%v err=%v", lease, ex, err)
	}
	if _, ex, _ := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimActiveMainTasks, Quantity: 1}); ex == nil || !ex.Hard {
		t.Fatalf("expected second acquire denied, got %+v", ex)
	}
	if err := s.ReleaseRef(ctx, "task:t1"); err != nil {
		t.Fatalf("ReleaseRef: %v", err)
	}
	if lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimActiveMainTasks, Quantity: 1}); err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("expected acquire after release: lease=%v ex=%v err=%v", lease, ex, err)
	}
}

func TestLeaseCommitRecordsUsageEvent(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	worker := Subject{Kind: KindWorker, Name: "w1"}
	lease, ex, err := s.Acquire(ctx, AcquireRequest{
		Subject:   worker,
		Team:      "alpha",
		Dimension: DimToolCalls,
		Quantity:  1,
		Ref:       "mcp:docs:w1",
		Actor:     "lin",
	})
	if err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("Acquire: lease=%v ex=%+v err=%v", lease, ex, err)
	}
	if err := lease.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := lease.Commit(ctx); err != nil {
		t.Fatalf("second Commit: %v", err)
	}
	usage, err := s.ListUsage(ctx, UsageQuery{Subject: &worker, Team: "alpha", Dimension: DimToolCalls})
	if err != nil {
		t.Fatalf("ListUsage: %v", err)
	}
	if len(usage.Events) != 1 {
		t.Fatalf("events=%+v, want 1", usage.Events)
	}
	ev := usage.Events[0]
	if ev.Subject != worker || ev.Team != "alpha" || ev.Dimension != DimToolCalls ||
		ev.Quantity != 1 || ev.Source != "control-plane" || ev.Ref != "mcp:docs:w1" || ev.Actor != "lin" {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestStorageDeltaClampsAtZero(t *testing.T) {
	ctx := context.Background()
	s := testService(t, NewMemoryStore())
	team := Subject{Kind: KindTeam, Name: "alpha"}
	putPolicy(t, s, team, 0, Limit{Dimension: DimTaskArtifactsBytes, Limit: 100, Overage: OverageBlock})
	lease, ex, err := s.Acquire(ctx, AcquireRequest{Subject: team, Dimension: DimTaskArtifactsBytes, Quantity: 40})
	if err != nil || lease == nil || (ex != nil && ex.Hard) {
		t.Fatalf("Acquire: %v %v", lease, ex)
	}
	if err := lease.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, _, err := s.Record(ctx, RecordRequest{Subject: team, Dimension: DimTaskArtifactsBytes, Quantity: -100}); err != nil {
		t.Fatalf("Record negative: %v", err)
	}
	st, _ := s.Status(ctx, team, "alpha")
	if st.Dimensions[DimTaskArtifactsBytes].Used != 0 {
		t.Fatalf("used=%d, want 0", st.Dimensions[DimTaskArtifactsBytes].Used)
	}
}

func TestGatewayMeteringDuplicateAcrossRestart(t *testing.T) {
	ctx := context.Background()
	fake := ossfake.NewMemory()
	s := testService(t, NewOSSStore(fake))
	team := Subject{Kind: KindTeam, Name: "alpha"}
	created, _, err := s.Record(ctx, RecordRequest{EventID: "gw-1", Subject: team, Dimension: DimTokens, Quantity: 7, Source: "gateway"})
	if err != nil || !created {
		t.Fatalf("Record: %v %v", created, err)
	}
	// Simulate duplicate event delivery after a restart.
	s2 := testService(t, NewOSSStore(fake))
	created, _, err = s2.Record(ctx, RecordRequest{EventID: "gw-1", Subject: team, Dimension: DimTokens, Quantity: 7, Source: "gateway"})
	if err != nil || created {
		t.Fatalf("duplicate after restart: %v %v", created, err)
	}
}
