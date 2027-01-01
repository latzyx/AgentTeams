package solodev

// Skill-refinement experiments (docs/design/solo-dev-team.zh-CN.md §13, the
// Harness² evaluation §4 S2): refine a project's distilled skills against the
// real requirement pool instead of a benchmark. One experiment runs the
// Propose–Probe–Compose shape on one already-outcome-requirement:
//
//	base probe    — the same requirement re-run through the closed loop,
//	                no skill edit (the contrast baseline)
//	edit probe    — the same requirement re-run with the candidate skill
//	                edit active (seeded into the session worktree when the
//	                execution layer provides one)
//
// The evidence is the loop's own delivery verdict (status, self-heal rounds,
// merge result, regression checks) — no ground-truth answers. Adoption is a
// human decision (guardrail 2): an experiment that reaches awaiting_review is
// applied to the SKILL.md only when an admin approves it.
//
// The proposer is pluggable: a RefineProposer implementation (from an
// independent Harness repo) can produce candidate edits automatically; Core
// ships none and admins can always propose manually through the API.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// Experiment statuses.
const (
	RefineStatusProposed    = "proposed"        // created, awaiting a candidate edit
	RefineStatusProbing     = "probing"         // probe pair executing in the closed loop
	RefineStatusAwaitReview = "awaiting_review" // evidence collected, human decision pending
	RefineStatusAdopted     = "adopted"
	RefineStatusRejected    = "rejected"
	RefineStatusFailed      = "failed"
)

// Contrast verdicts.
const (
	RefineVerdictImproved = "improved"
	RefineVerdictEqual    = "equal"
	RefineVerdictWorse    = "worse"
)

// Requirement refine roles.
const (
	RefineRoleProbeBase = "probe-base"
	RefineRoleProbeEdit = "probe-edit"
)

// RefineEdit is one candidate skill edit under test. Lesson is the
// Harness²-style "lesson" (what to change); Cue is the applicability cue;
// Confidence records how strong the supporting evidence is claimed to be.
type RefineEdit struct {
	SkillName   string `json:"skillName"`
	Lesson      string `json:"lesson"`
	Cue         string `json:"cue,omitempty"`
	Description string `json:"description,omitempty"`
	Confidence  string `json:"confidence,omitempty"`
	Source      string `json:"source,omitempty"` // manual | <proposer name>
}

// RefineOutcome is the loop's own delivery verdict of one requirement.
type RefineOutcome struct {
	Status       string `json:"status"`
	HealAttempts int    `json:"healAttempts"`
	Merged       bool   `json:"merged"`
	ChecksPassed int    `json:"checksPassed"`
	ChecksTotal  int    `json:"checksTotal"`
}

// RefineEvidence is the behavioral contrast of one experiment.
type RefineEvidence struct {
	Base    *RefineOutcome `json:"base"`
	Probe   *RefineOutcome `json:"probe"`
	Verdict string         `json:"verdict"`
	Note    string         `json:"note,omitempty"`
}

type RefineReview struct {
	Approved bool      `json:"approved"`
	By       string    `json:"by"`
	Comment  string    `json:"comment,omitempty"`
	At       time.Time `json:"at"`
}

// RefineExperiment is one refinement run over one base requirement.
type RefineExperiment struct {
	ID                string          `json:"id"`
	SkillName         string          `json:"skillName"`
	BaseRequirementID string          `json:"baseRequirementId"`
	ProbeBaseID       string          `json:"probeBaseId,omitempty"`
	ProbeEditID       string          `json:"probeEditId,omitempty"`
	Status            string          `json:"status"`
	Edit              *RefineEdit     `json:"edit,omitempty"`
	Evidence          *RefineEvidence `json:"evidence,omitempty"`
	Review            *RefineReview   `json:"review,omitempty"`
	Note              string          `json:"note,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

// MaxRefineExperiments bounds the experiment history per project document.
const MaxRefineExperiments = 50

// ── Pluggable proposer registry (mirrors exec.RegisterAdapter) ─────────

// RefineProposalRequest is what a proposer sees: the base requirement and
// its outcome, plus the project's current skill inventory.
type RefineProposalRequest struct {
	Project string
	Skill   string
	BaseReq string
	Title   string
	Body    string
	Base    *RefineOutcome
	Skills  []SkillSummary
}

// SkillSummary is the proposer-scoped view of one distilled skill.
type SkillSummary struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Lessons     []string `json:"lessons,omitempty"`
}

// RefineProposer produces candidate skill edits for an experiment. Core
// ships none; implementations register from their own repositories.
type RefineProposer interface {
	Name() string
	Propose(ctx context.Context, req RefineProposalRequest) ([]RefineEdit, error)
}

var (
	refineProposerMu   sync.Mutex
	refineProposerRegs = map[string]func() RefineProposer{}
)

// RegisterRefineProposer makes a proposer implementation available to the
// refinement runner (build-time injection from its own repo).
func RegisterRefineProposer(name string, factory func() RefineProposer) {
	refineProposerMu.Lock()
	defer refineProposerMu.Unlock()
	refineProposerRegs[name] = factory
}

// RefineProposerByName returns a fresh proposer instance, or nil when the
// name is not registered.
func RefineProposerByName(name string) RefineProposer {
	refineProposerMu.Lock()
	defer refineProposerMu.Unlock()
	if f, ok := refineProposerRegs[name]; ok {
		return f()
	}
	return nil
}

// RegisteredRefineProposers lists the registered proposer names.
func RegisteredRefineProposers() []string {
	refineProposerMu.Lock()
	defer refineProposerMu.Unlock()
	out := make([]string, 0, len(refineProposerRegs))
	for name := range refineProposerRegs {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// EnvRefineAdapter selects the auto-proposer: when set to a registered
// proposer name, StartRefine asks it for candidate edits. Unset (the
// default) keeps proposals manual through the API.
const EnvRefineAdapter = "AGENTTEAMS_SOLODEV_REFINE_ADAPTER"

// ── Evidence extraction & contrast ─────────────────────────────────────

// refineOutcomeOf extracts the loop's own delivery verdict from a finished
// requirement. Merged reflects the delivery merge-back timeline event.
func refineOutcomeOf(req *Requirement) *RefineOutcome {
	o := &RefineOutcome{Status: req.Status, HealAttempts: req.HealAttempts}
	for _, ev := range req.Timeline {
		if ev.Action == "merged" {
			o.Merged = true
			break
		}
	}
	for i := len(req.Runs) - 1; i >= 0; i-- {
		if req.Runs[i].Stage == "verifying" {
			for _, c := range req.Runs[i].Checks {
				o.ChecksTotal++
				if c.OK {
					o.ChecksPassed++
				}
			}
			break
		}
	}
	return o
}

// compareRefineOutcomes contrasts the edit probe against the base probe on
// the same requirement: the loop's delivery verdict is the only judge.
func compareRefineOutcomes(base, probe *RefineOutcome) string {
	done := func(o *RefineOutcome) bool { return o != nil && o.Status == StatusDone }
	switch {
	case done(probe) && !done(base):
		return RefineVerdictImproved
	case !done(probe) && done(base):
		return RefineVerdictWorse
	case done(probe) && done(base):
		if probe.HealAttempts < base.HealAttempts {
			return RefineVerdictImproved
		}
		if probe.HealAttempts > base.HealAttempts {
			return RefineVerdictWorse
		}
		return RefineVerdictEqual
	default:
		return RefineVerdictEqual
	}
}

// ── Service API ────────────────────────────────────────────────────────

// RefineStartInput selects the task to refine skills against.
type RefineStartInput struct {
	RequirementID string `json:"requirementId"`
	SkillName     string `json:"skillName,omitempty"`
}

func findRefineExperiment(state *State, id string) *RefineExperiment {
	for _, e := range state.Refine {
		if e.ID == id {
			return e
		}
	}
	return nil
}

// StartRefine opens a refinement experiment over a requirement that already
// has an outcome (done or needs_human). When s.Refiner is configured, it is
// asked for candidate edits right away; otherwise the experiment waits for a
// manual proposal.
func (s *Service) StartRefine(ctx context.Context, in RefineStartInput, actor string) (*RefineExperiment, error) {
	var exp *RefineExperiment
	_, err := s.mutate(ctx, func(state *State) error {
		base := findRequirement(state, in.RequirementID)
		if base == nil {
			return errorf(404, "需求不存在：%s", in.RequirementID)
		}
		if base.Status != StatusDone && base.Status != StatusNeedsHuman {
			return errorf(409, "精炼任务必须选择已有结果（done / needs_human）的需求，当前：%s", base.Status)
		}
		if base.RefineRole != "" {
			return errorf(400, "精炼探针需求不能作为新的精炼基线：%s", base.ID)
		}
		if len(state.Refine) >= MaxRefineExperiments {
			return errorf(400, "精炼实验数已达上限 %d，请先清理已完结实验", MaxRefineExperiments)
		}
		skillName := strings.TrimSpace(in.SkillName)
		if skillName == "" {
			skillName = base.SkillName
		}
		if skillName == "" {
			return errorf(400, "无法确定精炼目标技能，请显式指定 skillName")
		}
		if validateSkillName(skillName) != nil {
			return errorf(400, "技能名不合法：%s", skillName)
		}
		now := s.now()
		exp = &RefineExperiment{
			ID:                "refine-" + slugKey(fmt.Sprintf("%s|%s|%d", base.ID, skillName, now.UnixNano())),
			SkillName:         skillName,
			BaseRequirementID: base.ID,
			Status:            RefineStatusProposed,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		state.Refine = append(state.Refine, exp)
		base.Timeline = append(base.Timeline, Event{At: now, Actor: actor, Action: "refine-start",
			Detail: fmt.Sprintf("技能精炼实验 %s 已创建（目标技能 %s）", exp.ID, skillName)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "refine-start", exp.ID, "skill="+exp.SkillName)
	// Auto-proposal runs outside the mutate loop: a proposer may be slow
	// (model call) and must never hold the state-document write lock.
	if s.Refiner != nil {
		edits, perr := s.Refiner.Propose(ctx, s.refineProposalRequest(ctx, exp))
		_, merr := s.mutate(ctx, func(state *State) error {
			e := findRefineExperiment(state, exp.ID)
			if e == nil || e.Status != RefineStatusProposed {
				return nil
			}
			if perr != nil {
				e.Note = fmt.Sprintf("自动提案失败（%s）：%v；可人工提交提案", s.Refiner.Name(), perr)
				return nil
			}
			if len(edits) > 0 {
				edit := edits[0]
				if edit.SkillName == "" {
					edit.SkillName = exp.SkillName
				}
				edit.Source = s.Refiner.Name()
				e.Edit = &edit
				e.Note = ""
			} else {
				e.Note = fmt.Sprintf("自动提案（%s）未产生候选编辑；可人工提交提案", s.Refiner.Name())
			}
			e.UpdatedAt = s.now()
			return nil
		})
		if merr != nil {
			return s.reloadRefine(ctx, exp.ID)
		}
	}
	return s.reloadRefine(ctx, exp.ID)
}

func (s *Service) reloadRefine(ctx context.Context, id string) (*RefineExperiment, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if e := findRefineExperiment(state, id); e != nil {
		return e, nil
	}
	return nil, errorf(404, "精炼实验不存在：%s", id)
}

// refineProposalRequest builds the proposer's view of the experiment.
func (s *Service) refineProposalRequest(ctx context.Context, exp *RefineExperiment) RefineProposalRequest {
	req := RefineProposalRequest{
		Project: s.Project,
		Skill:   exp.SkillName,
		BaseReq: exp.BaseRequirementID,
	}
	state, err := s.Store.Load(ctx)
	if err == nil {
		if base := findRequirement(state, exp.BaseRequirementID); base != nil {
			req.Title, req.Body = base.Title, base.Body
			req.Base = refineOutcomeOf(base)
		}
		for _, sk := range state.Skills {
			lessons := append([]string(nil), sk.Lessons...)
			req.Skills = append(req.Skills, SkillSummary{Name: sk.Name, Description: sk.Description, Lessons: lessons})
		}
	}
	return req
}

// SubmitRefineProposal attaches (or replaces) the candidate skill edit of a
// proposed experiment. Explicit human proposals always win over auto ones.
func (s *Service) SubmitRefineProposal(ctx context.Context, id string, in RefineEdit, actor string) (*RefineExperiment, error) {
	in.Lesson = strings.TrimSpace(in.Lesson)
	in.Cue = strings.TrimSpace(in.Cue)
	in.Description = strings.TrimSpace(in.Description)
	in.Confidence = strings.TrimSpace(in.Confidence)
	if in.Lesson == "" {
		return nil, errorf(400, "提案 lesson 不能为空")
	}
	if len([]rune(in.Lesson)) > 500 || len([]rune(in.Cue)) > 300 || len([]rune(in.Description)) > 500 {
		return nil, errorf(400, "提案内容过长（lesson ≤500，cue/description ≤500/300 字）")
	}
	in.Source = "manual"
	var exp *RefineExperiment
	_, err := s.mutate(ctx, func(state *State) error {
		e := findRefineExperiment(state, id)
		if e == nil {
			return errorf(404, "精炼实验不存在：%s", id)
		}
		if e.Status != RefineStatusProposed {
			return errorf(409, "实验当前状态不可提交提案：%s", e.Status)
		}
		// An empty skill name defaults to the experiment's target skill.
		in.SkillName = strings.TrimSpace(in.SkillName)
		if in.SkillName == "" {
			in.SkillName = e.SkillName
		}
		if err := validateSkillName(in.SkillName); err != nil {
			return err
		}
		edit := in
		e.Edit = &edit
		e.Note = fmt.Sprintf("人工提案（by %s）", actor)
		e.UpdatedAt = s.now()
		if base := findRequirement(state, e.BaseRequirementID); base != nil {
			base.Timeline = append(base.Timeline, Event{At: e.UpdatedAt, Actor: actor, Action: "refine-proposal",
				Detail: fmt.Sprintf("实验 %s 收到候选技能编辑：%s", e.ID, edit.Lesson)})
		}
		exp = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "refine-proposal", id, "skill="+in.SkillName)
	return exp, nil
}

// RefineExperiments lists the project's refinement experiments, newest first.
func (s *Service) RefineExperiments(ctx context.Context) ([]*RefineExperiment, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]*RefineExperiment(nil), state.Refine...)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// RefineExperimentOf returns one experiment by ID.
func (s *Service) RefineExperimentOf(ctx context.Context, id string) (*RefineExperiment, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if e := findRefineExperiment(state, id); e != nil {
		return e, nil
	}
	return nil, errorf(404, "精炼实验不存在：%s", id)
}

// RunRefineProbe executes the contrastive probe pair through the real
// closed loop: the same requirement twice — once without the edit (base) and
// once with the candidate skill active — then records the evidence and parks
// the experiment on awaiting_review. Nothing is adopted automatically.
func (s *Service) RunRefineProbe(ctx context.Context, id, actor string) (*RefineExperiment, error) {
	// Phase 1: create the probe pair (and open the edit probe's session so
	// the candidate skill lands in its worktree before execution).
	exp, err := s.createRefineProbes(ctx, id, actor)
	if err != nil {
		return nil, err
	}
	// Phase 2: run both probes through the ordinary loop (bounded steps).
	baseRun, baseErr := s.Run(ctx, exp.ProbeBaseID, actor)
	editRun, editErr := s.Run(ctx, exp.ProbeEditID, actor)
	// Phase 3: record the contrast as evidence; adoption stays human.
	return s.recordRefineEvidence(ctx, exp.ID, baseRun, baseErr, editRun, editErr, actor)
}

func (s *Service) createRefineProbes(ctx context.Context, id, actor string) (*RefineExperiment, error) {
	var exp *RefineExperiment
	_, err := s.mutate(ctx, func(state *State) error {
		e := findRefineExperiment(state, id)
		if e == nil {
			return errorf(404, "精炼实验不存在：%s", id)
		}
		if e.Status != RefineStatusProposed || e.Edit == nil {
			return errorf(409, "实验需要 proposed 状态与候选编辑才能开探针，当前：%s", e.Status)
		}
		base := findRequirement(state, e.BaseRequirementID)
		if base == nil {
			return errorf(404, "基线需求不存在：%s", e.BaseRequirementID)
		}
		now := s.now()
		baseID := "req-" + slugKey(fmt.Sprintf("%s|probe-base|%s|%d", base.ID, e.ID, now.UnixNano()))
		editID := "req-" + slugKey(fmt.Sprintf("%s|probe-edit|%s|%d", base.ID, e.ID, now.UnixNano()))

		probeBase := s.newRefineProbe(base, baseID, e, RefineRoleProbeBase, now)
		probeEdit := s.newRefineProbe(base, editID, e, RefineRoleProbeEdit, now)
		probeEdit.MatchedSkills = []string{e.SkillName}

		// Layer mode: open the edit probe's session right away so the
		// candidate SKILL.md is seeded into its worktree before the loop
		// executes; the base probe runs unseeded as the contrast baseline.
		// Embedded mode has no execution workspace — the note records that
		// honestly instead of pretending the edit was injected.
		var note string
		if s.execActive() {
			if _, _, werr := s.workspace(ctx, state, probeEdit, true, now); werr != nil {
				return werr
			}
			fw, ok := s.Exec.(exec.FileWriter)
			if ok {
				content := s.renderCandidateSkill(state, e.Edit)
				_ = fw.WriteFile(ctx, probeEdit.Session.ID, "skills/"+e.SkillName+"/SKILL.md", content)
				note = "候选技能已注入探针工作区 skills/" + e.SkillName + "/SKILL.md"
			}
		} else {
			note = "嵌入式模式无执行工作区，候选技能仅随实验记录（真实行为对比需执行层/harness 模式）"
		}

		state.Requirements = append(state.Requirements, probeBase, probeEdit)
		e.ProbeBaseID, e.ProbeEditID = baseID, editID
		e.Status = RefineStatusProbing
		e.Note = note
		e.UpdatedAt = now
		exp = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "refine-probe", id, "base="+exp.ProbeBaseID+" edit="+exp.ProbeEditID)
	return exp, nil
}

// newRefineProbe clones the base requirement as a refinement probe: same
// task, same feature marker, tagged with the experiment linkage.
func (s *Service) newRefineProbe(base *Requirement, id string, exp *RefineExperiment, role string, now time.Time) *Requirement {
	cat := classify(base.Title, base.Body, base.Tags)
	return &Requirement{
		ID:         id,
		Title:      base.Title,
		Body:       base.Body,
		Source:     "refine",
		Tags:       append([]string{"refine"}, base.Tags...),
		Priority:   base.Priority,
		Status:     StatusPlanned,
		CreatedAt:  now,
		UpdatedAt:  now,
		SkillName:  exp.SkillName,
		FeatureKey: base.FeatureKey,
		RefineID:   exp.ID,
		RefineRole: role,
		Plan:       buildPlan(&Requirement{Title: base.Title, Body: base.Body}, cat, nil),
		Timeline: []Event{{At: now, Actor: "system", Action: "refine-probe",
			Detail: fmt.Sprintf("精炼实验 %s 的 %s 探针", exp.ID, role)}},
	}
}

// renderCandidateSkill renders the candidate SKILL.md content of an edit:
// the current skill (or a fresh classification-derived record) with the
// candidate lesson/cue/description applied.
func (s *Service) renderCandidateSkill(state *State, edit *RefineEdit) string {
	candidate := &Skill{
		Name:    edit.SkillName,
		Version: 1,
		Path:    s.skillPath(context.Background(), state.Team, edit.SkillName),
		Steps:   []string{"澄清需求与验收标准", "实现变更并更新示例工程", "运行检查与回归", "沉淀技能与复盘"},
	}
	if sk := findSkill(state, edit.SkillName); sk != nil {
		candidate.Version = sk.Version
		candidate.Description = sk.Description
		candidate.Tags = append([]string(nil), sk.Tags...)
		candidate.Steps = append([]string(nil), sk.Steps...)
		candidate.ReuseCount = sk.ReuseCount
	}
	if edit.Description != "" {
		candidate.Description = edit.Description
	}
	if candidate.Description == "" {
		candidate.Description = fmt.Sprintf("处理「%s」类需求的标准流程，来自一人开发团队闭环沉淀。", edit.SkillName)
	}
	if candidate.Tags == nil {
		candidate.Tags = []string{"通用"}
	}
	candidate.Lessons = append(candidate.Lessons, edit.Lesson)
	if edit.Cue != "" {
		candidate.Cue = edit.Cue
	}
	return RenderSkill(state.Team, candidate)
}

func (s *Service) recordRefineEvidence(ctx context.Context, expID string, baseRun *Requirement, baseErr error, editRun *Requirement, editErr error, actor string) (*RefineExperiment, error) {
	var exp *RefineExperiment
	_, err := s.mutate(ctx, func(state *State) error {
		e := findRefineExperiment(state, expID)
		if e == nil {
			return errorf(404, "精炼实验不存在：%s", expID)
		}
		now := s.now()
		if baseErr != nil || editErr != nil {
			e.Status = RefineStatusFailed
			e.Note = fmt.Sprintf("探针执行失败：base=%v edit=%v", baseErr, editErr)
			e.UpdatedAt = now
			exp = e
			return nil
		}
		base, probe := refineOutcomeOf(baseRun), refineOutcomeOf(editRun)
		verdict := compareRefineOutcomes(base, probe)
		note := ""
		if !s.execActive() {
			note = "嵌入式模式：探针走确定性执行器，不消费技能内容；行为对比需 harness 模式（设计文档 §12.5）"
		} else if !isHarnessSandbox(baseRun) {
			note = "确定性执行器不消费技能内容；真实行为对比需 harness 模式（设计文档 §12.5）"
		}
		e.Evidence = &RefineEvidence{Base: base, Probe: probe, Verdict: verdict, Note: note}
		e.Status = RefineStatusAwaitReview
		e.UpdatedAt = now
		if baseReq := findRequirement(state, e.BaseRequirementID); baseReq != nil {
			baseReq.Timeline = append(baseReq.Timeline, Event{At: now, Actor: actor, Action: "refine-evaluate",
				Detail: fmt.Sprintf("实验 %s 探针完成，对比结论 %s（base heals=%d / edit heals=%d），待人工审核",
					e.ID, verdict, base.HealAttempts, probe.HealAttempts)})
		}
		exp = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "refine-evaluate", expID, "status="+exp.Status)
	return exp, nil
}

func isHarnessSandbox(req *Requirement) bool {
	return req != nil && req.Session != nil && strings.HasPrefix(req.Session.Sandbox, "harness:")
}

// RefineReviewInput is the admin's decision on an awaiting_review experiment.
type RefineReviewInput struct {
	Approve bool   `json:"approve"`
	Comment string `json:"comment,omitempty"`
}

// ReviewRefine applies (or rejects) the candidate edit. Approval is the
// guardrail-2 human decision: the skill is updated with the lesson and its
// Harness² provenance (experiment ID + verdict) baked into SKILL.md.
func (s *Service) ReviewRefine(ctx context.Context, id string, in RefineReviewInput, actor string) (*RefineExperiment, error) {
	in.Comment = strings.TrimSpace(in.Comment)
	var exp *RefineExperiment
	_, err := s.mutate(ctx, func(state *State) error {
		e := findRefineExperiment(state, id)
		if e == nil {
			return errorf(404, "精炼实验不存在：%s", id)
		}
		if e.Status != RefineStatusAwaitReview {
			return errorf(409, "实验当前状态不可审核：%s", e.Status)
		}
		now := s.now()
		e.Review = &RefineReview{Approved: in.Approve, By: actor, Comment: in.Comment, At: now}
		if in.Approve {
			s.applyRefineEdit(state, e, now)
			e.Status = RefineStatusAdopted
		} else {
			e.Status = RefineStatusRejected
		}
		e.Note = fmt.Sprintf("%s（by %s）", map[bool]string{true: "已采纳", false: "已驳回"}[in.Approve], actor)
		e.UpdatedAt = now
		if base := findRequirement(state, e.BaseRequirementID); base != nil {
			detail := fmt.Sprintf("实验 %s 人工审核：%s", e.ID, e.Note)
			if in.Approve {
				detail += "；技能 " + e.SkillName + " 已更新（证据：" + e.Evidence.Verdict + "）"
			}
			base.Timeline = append(base.Timeline, Event{At: now, Actor: actor, Action: "refine-review", Detail: detail})
		}
		exp = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "refine-review", id, fmt.Sprintf("approve=%t", in.Approve))
	return exp, nil
}

// applyRefineEdit folds the adopted edit into the distilled skill: lesson
// with provenance, optional cue/description, version bump and a re-render of
// the SKILL.md into the skill layer (same write path as feedback write-back).
func (s *Service) applyRefineEdit(state *State, e *RefineExperiment, now time.Time) {
	edit := e.Edit
	if edit == nil {
		return
	}
	sk := findSkill(state, edit.SkillName)
	if sk == nil {
		cat := classify(edit.SkillName, edit.Lesson, nil)
		sk = &Skill{
			Name:        edit.SkillName,
			Version:     1,
			Path:        s.skillPath(context.Background(), state.Team, edit.SkillName),
			Description: edit.Description,
			Tags:        cat.Tags,
			Steps:       cat.Steps,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if edit.Cue != "" {
			sk.Cue = edit.Cue
		}
		state.Skills = append(state.Skills, sk)
	}
	if edit.Description != "" && sk.Description != edit.Description {
		sk.Description = edit.Description
	}
	if edit.Cue != "" {
		sk.Cue = edit.Cue
	}
	lesson := edit.Lesson
	if e.Evidence != nil {
		lesson = fmt.Sprintf("%s（证据：精炼实验 %s，对比结论 %s）", edit.Lesson, e.ID, e.Evidence.Verdict)
	}
	if !containsString(sk.Lessons, lesson) {
		sk.Lessons = append(sk.Lessons, lesson)
	}
	sk.Version++
	sk.UpdatedAt = now
	sk.Path = s.skillPath(context.Background(), state.Team, sk.Name)
	content := RenderSkill(state.Team, sk)
	setWorkspaceFile(state, sk.Path, content)
	if s.Store != nil {
		_ = s.Store.WriteSkill(context.Background(), s.writeScope(context.Background(), state.Team), sk.Name, content)
	}
}
