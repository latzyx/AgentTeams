package solodev

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// fakeLayer is an in-memory execution layer for engine-level tests: it
// records the contract interactions (bind/open/deliver) and serves the
// loop's deterministic files from a map.
type fakeLayer struct {
	mu        sync.Mutex
	bindings  map[string]exec.Binding
	files     map[string]string // sessionID + "|" + path -> content
	bindCount int
	openCount int
	openErr   error
	deliverErr error
	delivered []string
}

func newFakeLayer() *fakeLayer {
	return &fakeLayer{bindings: map[string]exec.Binding{}, files: map[string]string{}}
}

func (f *fakeLayer) Name() string    { return "fake" }
func (f *fakeLayer) Enabled() bool   { return true }

func (f *fakeLayer) BindProject(_ context.Context, b exec.Binding) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bindCount++
	f.bindings[b.Project] = b
	return nil
}

func (f *fakeLayer) BindingOf(project string) (exec.Binding, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.bindings[project]
	return b, ok
}

func (f *fakeLayer) Open(_ context.Context, job exec.Job) (exec.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return exec.Session{}, f.openErr
	}
	f.openCount++
	branch := fmt.Sprintf("agentteams/solodev/%s/%s", job.Project, job.RequirementID)
	return exec.Session{ID: branch, Branch: branch, BaseSHA: "basesha", Head: "basesha", Sandbox: "fake"}, nil
}

func (f *fakeLayer) Observe(_ context.Context, sessionID string) (exec.Observation, error) {
	return exec.Observation{Branch: sessionID, Head: "head", Dirty: true}, nil
}

func (f *fakeLayer) Deliver(_ context.Context, sessionID string, _ exec.DeliverOptions) (exec.DeliverResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deliverErr != nil {
		return exec.DeliverResult{}, f.deliverErr
	}
	f.delivered = append(f.delivered, sessionID)
	return exec.DeliverResult{Branch: sessionID, MergedInto: "main", MergeCommit: "mergecommit"}, nil
}

func (f *fakeLayer) Abort(_ context.Context, sessionID string) error { return nil }

func (f *fakeLayer) WriteFile(_ context.Context, sessionID, relPath, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[sessionID+"|"+relPath] = content
	return nil
}

func (f *fakeLayer) ReadFile(_ context.Context, sessionID, relPath string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[sessionID+"|"+relPath], nil
}

func (f *fakeLayer) file(sessionID, relPath string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.files[sessionID+"|"+relPath]
}

func TestEngineExecLayerFlow(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newFakeLayer()
	svc.Exec = fake

	cfg, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "main", "admin")
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if cfg.Layer != "fake" || cfg.Source.Path != "/repos/web" || cfg.BaseBranch != "main" {
		t.Fatalf("binding config: %+v", cfg)
	}
	state, _ := svc.Store.Load(ctx)
	if state.Execution == nil || state.Execution.Layer != "fake" {
		t.Fatalf("binding not persisted: %+v", state.Execution)
	}
	binding, err := svc.Binding(ctx)
	if err != nil || binding == nil || binding.Layer != "fake" {
		t.Fatalf("binding view: %+v err=%v", binding, err)
	}

	req, err := svc.CreateRequirement(ctx, RequirementInput{
		Title: "为表单增加必填项校验", Body: "校验必填字段并给出错误提示", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// planned → working opens the session and writes into the worktree.
	step1, err := svc.Step(ctx, req.ID, "admin")
	if err != nil || step1.Status != StatusWorking {
		t.Fatalf("step1: %v status=%s block=%s", err, step1.Status, step1.BlockReason)
	}
	if step1.Session == nil || step1.Session.Branch == "" || step1.Session.Sandbox != "fake" {
		t.Fatalf("session not recorded: %+v", step1.Session)
	}
	for _, p := range []string{"solodev/index.html", "solodev/validation.js", "solodev/tests.json"} {
		if fake.file(step1.Session.ID, p) == "" {
			t.Fatalf("seed missing in worktree: %s", p)
		}
	}
	if !strings.Contains(fake.file(step1.Session.ID, "solodev/validation.js"), "function "+req.FeatureKey+"(") {
		t.Fatal("implementation not written into worktree")
	}
	// The embedded document workspace stays untouched in layer mode.
	state, _ = svc.Store.Load(ctx)
	if len(state.Workspace) != 0 {
		t.Fatalf("document workspace must stay empty in layer mode: %v", state.Workspace)
	}

	done, err := svc.Run(ctx, req.ID, "admin")
	if err != nil || done.Status != StatusDone {
		t.Fatalf("run: %v status=%s block=%s", err, done.Status, done.BlockReason)
	}
	if len(fake.delivered) != 1 || fake.delivered[0] != step1.Session.ID {
		t.Fatalf("deliver not called: %v", fake.delivered)
	}
	var merged bool
	var execOpen bool
	for _, ev := range done.Timeline {
		if ev.Action == "merged" && strings.Contains(ev.Detail, "main") {
			merged = true
		}
		if ev.Action == "exec-open" {
			execOpen = true
		}
	}
	if !merged || !execOpen {
		t.Fatalf("timeline missing exec events: %+v", done.Timeline)
	}
	if done.Session.Head != "mergecommit" {
		t.Fatalf("session head not updated: %+v", done.Session)
	}
	// Skill distillation still lands in the document (skill center view).
	skills, _ := svc.Skills(ctx)
	if len(skills) != 1 {
		t.Fatalf("skills not distilled: %v", skills)
	}
}

func TestEngineExecOpenFailureNeedsHuman(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newFakeLayer()
	fake.openErr = errors.New("sandbox unavailable")
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "sandbox unavailable") {
		t.Fatalf("expected needs_human with layer failure: %+v", step)
	}
}

func TestEngineDeliverConflictNeedsHuman(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newFakeLayer()
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	// Advance to delivered: working → verifying (heal) → delivered.
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	fake.deliverErr = exec.ErrMergeConflict
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "冲突") {
		t.Fatalf("expected needs_human on conflict: %+v", step)
	}
}

func TestEngineUnboundProjectNeedsHuman(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	svc.Exec = newFakeLayer()
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "未绑定") {
		t.Fatalf("expected needs_human for unbound project: %+v", step)
	}
}

// TestEngineExecLayerDisabledMidLoop pins the loud failure when the layer
// is switched off while a requirement still has an open session.
func TestEngineExecLayerDisabledMidLoop(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	svc.Exec = newFakeLayer()
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	svc.Exec = nil // operator disables the layer mid-loop
	step, err := svc.Step(ctx, req.ID, "admin")
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if step.Status != StatusNeedsHuman || !strings.Contains(step.BlockReason, "执行层已禁用") {
		t.Fatalf("expected loud needs_human: %+v", step)
	}
}

// TestEngineExecRebindAfterRestart pins that a fresh service (new layer
// with empty bindings) re-creates the binding from the persisted state
// document, so delivery keeps working after a controller restart.
func TestEngineExecRebindAfterRestart(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, DefaultTeam, nil)
	fake := newFakeLayer()
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验 需求", Body: "校验", Source: "dashboard"}, "admin")
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	restarted := NewService(store, DefaultTeam, nil)
	// A restart keeps the on-disk worktrees (files) but loses in-memory
	// bindings — the fresh layer must re-bind from the persisted document.
	fresh := newFakeLayer()
	for k, v := range fake.files {
		fresh.files[k] = v
	}
	restarted.Exec = fresh
	done, err := restarted.Run(ctx, req.ID, "admin")
	if err != nil || done.Status != StatusDone {
		t.Fatalf("run after restart: %v status=%s block=%s", err, done.Status, done.BlockReason)
	}
	if fresh.bindCount == 0 {
		t.Fatal("binding was not re-created from the persisted document")
	}
	if len(fresh.delivered) != 1 {
		t.Fatalf("delivery after restart missing: %v", fresh.delivered)
	}
}
