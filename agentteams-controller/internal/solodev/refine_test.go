package solodev

// Tests for skill-refinement experiments (design doc §13): the contrastive
// probe pair through the real closed loop, evidence & verdict computation,
// the human review gate (guardrail 2) and the pluggable proposer registry.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// runToTerminal drives a requirement to done or needs_human (Run's loop but
// tolerant of the cap).
func runToTerminal(t *testing.T, ctx context.Context, svc *Service, id, actor string) *Requirement {
	t.Helper()
	req, err := svc.Run(ctx, id, actor)
	if err != nil {
		t.Fatalf("run %s: %v", id, err)
	}
	return req
}

func refineBaseRequirement(t *testing.T, ctx context.Context, svc *Service) *Requirement {
	t.Helper()
	req, err := svc.CreateRequirement(ctx, RequirementInput{
		Title: "为表单增加必填项校验", Body: "校验必填字段并给出错误提示", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create base: %v", err)
	}
	return runToTerminal(t, ctx, svc, req.ID, "admin")
}

func TestRefineLifecycleEmbeddedAdopt(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	base := refineBaseRequirement(t, ctx, svc)
	if base.Status != StatusDone {
		t.Fatalf("base must be done: %s (%s)", base.Status, base.BlockReason)
	}

	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatalf("start refine: %v", err)
	}
	if exp.Status != RefineStatusProposed || exp.SkillName != base.SkillName || exp.BaseRequirementID != base.ID {
		t.Fatalf("experiment shape: %+v", exp)
	}

	// Review before any evidence is a 409 (guardrail 2 gate).
	if _, err := svc.ReviewRefine(ctx, exp.ID, RefineReviewInput{Approve: true}, "admin"); err == nil {
		t.Fatal("review before evidence must fail")
	}

	// Probe without a candidate edit is a 409.
	if _, err := svc.RunRefineProbe(ctx, exp.ID, "admin"); err == nil {
		t.Fatal("probe without proposal must fail")
	}

	exp, err = svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{
		Lesson:     "表单校验必须先梳理字段清单再实现，避免遗漏必填项",
		Cue:        "需求涉及表单与校验时",
		Confidence: "单需求对比",
	}, "admin")
	if err != nil {
		t.Fatalf("proposal: %v", err)
	}
	if exp.Edit == nil || exp.Edit.Source != "manual" || exp.Edit.SkillName != base.SkillName {
		t.Fatalf("edit not attached: %+v", exp.Edit)
	}

	exp, err = svc.RunRefineProbe(ctx, exp.ID, "admin")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if exp.Status != RefineStatusAwaitReview {
		t.Fatalf("experiment must await review: %s (%s)", exp.Status, exp.Note)
	}
	if exp.Evidence == nil || exp.Evidence.Base == nil || exp.Evidence.Probe == nil {
		t.Fatalf("evidence missing: %+v", exp.Evidence)
	}
	if exp.Evidence.Base.Status != StatusDone || exp.Evidence.Probe.Status != StatusDone {
		t.Fatalf("both probes must complete the loop: %+v", exp.Evidence)
	}
	if exp.Evidence.Verdict != RefineVerdictImproved && exp.Evidence.Verdict != RefineVerdictEqual {
		t.Fatalf("unexpected verdict: %s", exp.Evidence.Verdict)
	}
	// Probe requirements are real closed-loop requirements, linked back.
	baseState, _ := svc.Store.Load(ctx)
	var probeBase, probeEdit *Requirement
	for _, r := range baseState.Requirements {
		if r.RefineID == exp.ID {
			switch r.RefineRole {
			case RefineRoleProbeBase:
				probeBase = r
			case RefineRoleProbeEdit:
				probeEdit = r
			}
		}
	}
	if probeBase == nil || probeEdit == nil {
		t.Fatalf("probe requirements not linked: %+v", exp)
	}
	if probeBase.Source != "refine" || probeEdit.FeatureKey != base.FeatureKey {
		t.Fatalf("probe requirement shape: %+v / %+v", probeBase, probeEdit)
	}
	if probeEdit.MatchedSkills[0] != exp.SkillName {
		t.Fatalf("edit probe must match the refined skill: %+v", probeEdit.MatchedSkills)
	}

	// Adoption is the human decision: lesson lands in the skill with
	// provenance, version bumps, SKILL.md re-renders.
	skBefore := findSkillFromStore(ctx, svc.Store, exp.SkillName)
	exp, err = svc.ReviewRefine(ctx, exp.ID, RefineReviewInput{Approve: true, Comment: "采纳"}, "admin")
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if exp.Status != RefineStatusAdopted || exp.Review == nil || !exp.Review.Approved {
		t.Fatalf("adoption recorded: %+v", exp)
	}
	skAfter := findSkillFromStore(ctx, svc.Store, exp.SkillName)
	if skAfter == nil || skAfter.Version != skBefore.Version+1 {
		t.Fatalf("skill version not bumped: %+v", skAfter)
	}
	found := false
	for _, l := range skAfter.Lessons {
		if strings.Contains(l, "字段清单") && strings.Contains(l, exp.ID) && strings.Contains(l, exp.Evidence.Verdict) {
			found = true
		}
	}
	if !found {
		t.Fatalf("lesson with provenance missing: %+v", skAfter.Lessons)
	}
	if skAfter.Cue != "需求涉及表单与校验时" {
		t.Fatalf("cue not applied: %q", skAfter.Cue)
	}
	// The re-rendered SKILL.md carries the cue section.
	content := getWorkspaceFile(mustLoadState(t, ctx, svc), skAfter.Path)
	if !strings.Contains(content, "适用线索（cue）") {
		t.Fatalf("SKILL.md not re-rendered with cue: %s", content)
	}
	// Terminal experiments cannot be reviewed twice.
	if _, err := svc.ReviewRefine(ctx, exp.ID, RefineReviewInput{Approve: false}, "admin"); err == nil {
		t.Fatal("double review must fail")
	}
}

func mustLoadState(t *testing.T, ctx context.Context, svc *Service) *State {
	t.Helper()
	state, err := svc.Store.Load(ctx)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	return state
}

func TestRefineRejectPath(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	base := refineBaseRequirement(t, ctx, svc)
	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "一条被驳回的经验"}, "admin"); err != nil {
		t.Fatal(err)
	}
	exp, err = svc.RunRefineProbe(ctx, exp.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	exp, err = svc.ReviewRefine(ctx, exp.ID, RefineReviewInput{Approve: false, Comment: "证据不足"}, "admin")
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if exp.Status != RefineStatusRejected {
		t.Fatalf("rejected status: %s", exp.Status)
	}
	sk := findSkillFromStore(ctx, svc.Store, exp.SkillName)
	for _, l := range sk.Lessons {
		if strings.Contains(l, "被驳回的经验") {
			t.Fatal("rejected lesson must not reach the skill")
		}
	}
}

func TestRefineAdoptionCreatesMissingSkill(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	req, err := svc.CreateRequirement(ctx, RequirementInput{Title: "导出报表为 CSV", Body: "导出功能", Source: "dashboard"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// Block the base requirement on needs_human (no skill distilled yet).
	if _, err := svc.Step(ctx, req.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	svc.Exec = nil // layer off with no session: next step reports loudly; force needs_human path instead
	// Simplest deterministic base outcome with no skill: start the refine
	// on the planned requirement is invalid, so drive to done first.
	svc.Exec = newFakeLayer()
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	base := runToTerminal(t, ctx, svc, req.ID, "admin")
	if base.Status != StatusDone {
		t.Fatalf("base: %s %s", base.Status, base.BlockReason)
	}
	// Remove the distilled skill to simulate a needs_human-origin target.
	if _, err := svc.mutate(ctx, func(state *State) error {
		for i, sk := range state.Skills {
			if sk.Name == base.SkillName {
				state.Skills = append(state.Skills[:i], state.Skills[i+1:]...)
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	exp, serr := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if serr != nil {
		t.Fatal(serr)
	}
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "导出前先确认字段编码"}, "admin"); err != nil {
		t.Fatal(err)
	}
	exp, perr := svc.RunRefineProbe(ctx, exp.ID, "admin")
	if perr != nil {
		t.Fatal(perr)
	}
	exp, rerr := svc.ReviewRefine(ctx, exp.ID, RefineReviewInput{Approve: true}, "admin")
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	sk := findSkillFromStore(ctx, svc.Store, exp.SkillName)
	if sk == nil {
		t.Fatal("adoption must create the missing skill")
	}
	// The adopted refine lesson carries its provenance; the probe runs also
	// baked their own self-heal lessons in, so scan rather than index.
	found := false
	for _, l := range sk.Lessons {
		if strings.Contains(l, "字段编码") && strings.Contains(l, "精炼实验") {
			found = true
		}
	}
	if !found {
		t.Fatalf("adopted refine lesson missing: %+v", sk.Lessons)
	}
}

func TestRefineStartValidation(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	req, _ := svc.CreateRequirement(ctx, RequirementInput{Title: "表单校验需求", Body: "校验", Source: "dashboard"}, "admin")

	// Unknown requirement.
	if _, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: "req-none"}, "admin"); err == nil {
		t.Fatal("unknown requirement must 404")
	}
	// A requirement without an outcome cannot be a base.
	if _, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: req.ID}, "admin"); err == nil {
		t.Fatal("planned requirement must not start a refine")
	}
	base := refineBaseRequirement(t, ctx, svc)
	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// A probe requirement cannot become a new base.
	probes := refineProbeReqs(t, ctx, svc, exp)
	if _, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: probes[0].ID}, "admin"); err == nil {
		t.Fatal("probe requirement must not start a refine")
	}
	// Empty lesson proposal is a 400.
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "  "}, "admin"); err == nil {
		t.Fatal("empty lesson must 400")
	}
	// Unknown experiment 404s on every transition.
	if _, err := svc.SubmitRefineProposal(ctx, "refine-none", RefineEdit{SkillName: "solo-form-validation", Lesson: "x"}, "admin"); err == nil {
		t.Fatal("unknown experiment proposal must 404")
	}
	if _, err := svc.RunRefineProbe(ctx, "refine-none", "admin"); err == nil {
		t.Fatal("unknown experiment probe must 404")
	}
	if _, err := svc.ReviewRefine(ctx, "refine-none", RefineReviewInput{Approve: true}, "admin"); err == nil {
		t.Fatal("unknown experiment review must 404")
	}
}

func refineProbeReqs(t *testing.T, ctx context.Context, svc *Service, exp *RefineExperiment) []*Requirement {
	t.Helper()
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "经验"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunRefineProbe(ctx, exp.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	state := mustLoadState(t, ctx, svc)
	var out []*Requirement
	for _, r := range state.Requirements {
		if r.RefineID == exp.ID {
			out = append(out, r)
		}
	}
	if len(out) != 2 {
		t.Fatalf("expected 2 probe requirements, got %d", len(out))
	}
	return out
}

func TestCompareRefineOutcomes(t *testing.T) {
	done := func(heals int) *RefineOutcome {
		return &RefineOutcome{Status: StatusDone, HealAttempts: heals, Merged: true}
	}
	stuck := func(heals int) *RefineOutcome { return &RefineOutcome{Status: StatusNeedsHuman, HealAttempts: heals} }
	cases := []struct {
		name    string
		base    *RefineOutcome
		probe   *RefineOutcome
		verdict string
	}{
		{"edit unblocks a stuck base", stuck(2), done(0), RefineVerdictImproved},
		{"edit breaks a done base", done(1), stuck(1), RefineVerdictWorse},
		{"fewer heals wins", done(2), done(0), RefineVerdictImproved},
		{"more heals loses", done(0), done(2), RefineVerdictWorse},
		{"identical outcomes", done(1), done(1), RefineVerdictEqual},
		{"both stuck", stuck(2), stuck(2), RefineVerdictEqual},
	}
	for _, c := range cases {
		if got := compareRefineOutcomes(c.base, c.probe); got != c.verdict {
			t.Errorf("%s: got %s want %s", c.name, got, c.verdict)
		}
	}
	// Merged and check tallies are extracted from the requirement record.
	req := &Requirement{Status: StatusDone, HealAttempts: 1, Timeline: []Event{{Action: "merged"}},
		Runs: []Run{{Stage: "working", Status: "ok"}, {Stage: "verifying", Status: "ok", Checks: []CheckResult{
			{Name: "a", OK: true}, {Name: "b", OK: false}, {Name: "c", OK: true},
		}}}}
	o := refineOutcomeOf(req)
	if !o.Merged || o.ChecksPassed != 2 || o.ChecksTotal != 3 {
		t.Fatalf("outcome extraction: %+v", o)
	}
}

// fakeRefineProposer is the registry test double: one deterministic edit.
type fakeRefineProposer struct{ fail bool }

func (f *fakeRefineProposer) Name() string { return "fake-refiner" }
func (f *fakeRefineProposer) Propose(_ context.Context, req RefineProposalRequest) ([]RefineEdit, error) {
	if f.fail {
		return nil, errors.New("proposer unavailable")
	}
	if req.Base == nil {
		return nil, errors.New("base outcome missing from proposal request")
	}
	return []RefineEdit{{
		SkillName:  req.Skill,
		Lesson:     "自动提案：校验类需求先补用例再实现",
		Confidence: "单需求对比",
	}}, nil
}

func TestRefineProposerRegistryAndAutoProposal(t *testing.T) {
	RegisterRefineProposer("fake-refiner", func() RefineProposer { return &fakeRefineProposer{} })
	if !containsString(RegisteredRefineProposers(), "fake-refiner") {
		t.Fatal("proposer not registered")
	}
	if RefineProposerByName("fake-refiner") == nil || RefineProposerByName("missing") != nil {
		t.Fatal("registry lookup broken")
	}

	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	svc.Refiner = RefineProposerByName("fake-refiner")
	base := refineBaseRequirement(t, ctx, svc)
	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatalf("start with refiner: %v", err)
	}
	if exp.Edit == nil || exp.Edit.Source != "fake-refiner" || exp.Status != RefineStatusProposed {
		t.Fatalf("auto proposal not attached: %+v", exp)
	}
	// The auto path flows straight into the probe pair.
	exp, err = svc.RunRefineProbe(ctx, exp.ID, "admin")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if exp.Status != RefineStatusAwaitReview || exp.Evidence == nil {
		t.Fatalf("auto-proposed experiment must reach review: %+v", exp)
	}
}

func TestRefineAutoProposalFailureIsLoudButRecoverable(t *testing.T) {
	RegisterRefineProposer("failing-refiner", func() RefineProposer { return &fakeRefineProposer{fail: true} })
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	svc.Refiner = RefineProposerByName("failing-refiner")
	base := refineBaseRequirement(t, ctx, svc)
	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// The failure is recorded on the experiment, never silent, and the
	// experiment stays proposed so a human can submit a manual proposal.
	if exp.Status != RefineStatusProposed || exp.Edit != nil || !strings.Contains(exp.Note, "自动提案失败") {
		t.Fatalf("proposer failure handling: %+v", exp)
	}
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "人工兜底提案"}, "admin"); err != nil {
		t.Fatalf("manual proposal after failure: %v", err)
	}
}

// TestRefineLayerSeedsCandidateIntoWorktree pins the layer-mode mechanism:
// the edit probe's worktree receives skills/<name>/SKILL.md, the base
// probe's does not, and both run through the same closed loop.
func TestRefineLayerSeedsCandidateIntoWorktree(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)
	fake := newFakeLayer()
	svc.Exec = fake
	if _, err := svc.BindProject(ctx, exec.RepoSource{Kind: "local-path", Path: "/repos/web"}, "", "admin"); err != nil {
		t.Fatal(err)
	}
	base := refineBaseRequirement(t, ctx, svc)
	exp, err := svc.StartRefine(ctx, RefineStartInput{RequirementID: base.ID}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitRefineProposal(ctx, exp.ID, RefineEdit{SkillName: exp.SkillName, Lesson: "工作区注入经验"}, "admin"); err != nil {
		t.Fatal(err)
	}
	exp, err = svc.RunRefineProbe(ctx, exp.ID, "admin")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if exp.Status != RefineStatusAwaitReview {
		t.Fatalf("layer-mode experiment status: %s (%s)", exp.Status, exp.Note)
	}
	state := mustLoadState(t, ctx, svc)
	var seededSession, plainSession string
	for _, r := range state.Requirements {
		if r.RefineID != exp.ID || r.Session == nil {
			continue
		}
		if r.RefineRole == RefineRoleProbeEdit {
			seededSession = r.Session.ID
		}
		if r.RefineRole == RefineRoleProbeBase {
			plainSession = r.Session.ID
		}
	}
	if seededSession == "" || plainSession == "" {
		t.Fatal("both probes must have execution sessions in layer mode")
	}
	seeded := fake.file(seededSession, "skills/"+exp.SkillName+"/SKILL.md")
	if !strings.Contains(seeded, "工作区注入经验") {
		t.Fatalf("candidate skill not seeded into edit worktree: %q", seeded)
	}
	if fake.file(plainSession, "skills/"+exp.SkillName+"/SKILL.md") != "" {
		t.Fatal("base probe worktree must stay unseeded")
	}
	// The evidence note must state that the deterministic executor does not
	// consume skill content — honesty over a fake contrast.
	if !strings.Contains(exp.Evidence.Note, "确定性执行器") {
		t.Fatalf("evidence note missing honesty marker: %q", exp.Evidence.Note)
	}
}
