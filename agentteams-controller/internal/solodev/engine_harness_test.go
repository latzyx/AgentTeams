package solodev

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// harnessFakeLayer is a fakeLayer with a harness runtime attached: sessions
// open with harness:<runtime> and development delegates to the fake adapter.
type harnessFakeLayer struct {
	fakeLayer
	adapter *harnessFakeAdapter
	runErr  error
}

func newHarnessFakeLayer() *harnessFakeLayer {
	return &harnessFakeLayer{
		fakeLayer: fakeLayer{bindings: map[string]exec.Binding{}, files: map[string]string{}},
		adapter:   &harnessFakeAdapter{ok: true},
	}
}

func (f *harnessFakeLayer) Open(ctx context.Context, job exec.Job) (exec.Session, error) {
	sess, err := f.fakeLayer.Open(ctx, job)
	if err != nil {
		return exec.Session{}, err
	}
	sess.Sandbox = "harness:fake-harness"
	sess.ProcessID = "proc-open"
	sess.Generation = 1
	return sess, nil
}

// RunRequirement implements the optional RequirementRunner capability.
func (f *harnessFakeLayer) RunRequirement(_ context.Context, sessionID string, job exec.RequirementJob) (exec.RunReceipt, error) {
	if f.runErr != nil {
		return exec.RunReceipt{}, f.runErr
	}
	f.adapter.runs = append(f.adapter.runs, job.SessionID)
	return exec.RunReceipt{
		ProcessID: "proc-1",
		SessionID: "native-turn-7",
		Summary:   "developed in worktree",
		OK:        f.adapter.ok,
	}, nil
}

type harnessFakeAdapter struct {
	runs []string
	ok   bool
}

func TestEngineHarnessDelegationFlow(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newHarnessFakeLayer()
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, err := svc.CreateRequirement(ctx, RequirementInput{
		Title: "为表单增加必填项校验", Body: "校验必填字段并给出错误提示", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// One step opens the session, delegates to the harness runtime and
	// lands on verifying with the receipt as evidence.
	step1, err := svc.Step(ctx, req.ID, "admin")
	if err != nil || step1.Status != StatusVerifying {
		t.Fatalf("step1: %v status=%s block=%s", err, step1.Status, step1.BlockReason)
	}
	if step1.Session.Sandbox != "harness:fake-harness" || step1.Session.ProcessID != "proc-1" {
		t.Fatalf("session: %+v", step1.Session)
	}
	if len(fake.adapter.runs) != 1 || fake.adapter.runs[0] != step1.Session.ID {
		t.Fatalf("adapter runs: %v", fake.adapter.runs)
	}
	var harnessRun, receiptEvidence bool
	for _, ev := range step1.Timeline {
		if ev.Action == "harness-run" {
			harnessRun = true
		}
		if ev.Action == "verifying" && strings.Contains(ev.Detail, "确定性检查已跳过") {
			receiptEvidence = true
		}
	}
	if !harnessRun || !receiptEvidence {
		t.Fatalf("timeline: %+v", step1.Timeline)
	}
	// The deterministic executor must not have written its marker into the
	// worktree — the real implementation belongs to the harness runtime.
	if strings.Contains(fake.file(step1.Session.ID, "solodev/validation.js"), "function "+req.FeatureKey+"(") {
		t.Fatal("deterministic marker leaked into harness session")
	}

	done, err := svc.Run(ctx, req.ID, "admin")
	if err != nil || done.Status != StatusDone {
		t.Fatalf("run: %v status=%s block=%s", err, done.Status, done.BlockReason)
	}
	if len(fake.delivered) != 1 {
		t.Fatalf("delivery missing: %v", fake.delivered)
	}
	var merged bool
	for _, ev := range done.Timeline {
		if ev.Action == "merged" {
			merged = true
		}
	}
	if !merged {
		t.Fatalf("merge event missing: %+v", done.Timeline)
	}
}

func TestEngineHarnessFailureNeedsHuman(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newHarnessFakeLayer()
	fake.runErr = errors.New("model unavailable")
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "model unavailable") {
		t.Fatalf("expected needs_human on harness failure: %+v", step)
	}
}

func TestEngineHarnessReceiptNotOKNeedsHuman(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newHarnessFakeLayer()
	fake.adapter.ok = false
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "回执未通过") {
		t.Fatalf("expected needs_human on failed receipt: %+v", step)
	}
}
