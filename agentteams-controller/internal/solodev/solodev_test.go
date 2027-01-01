package solodev

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func adminContext() context.Context {
	return context.WithValue(context.Background(), authpkg.CallerKeyForTest(),
		&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
}

func newTestService() *Service {
	return NewService(NewMemoryStore(), DefaultTeam, nil)
}

func TestClosedLoopDistillsSkillAndReusesWithLearning(t *testing.T) {
	ctx := context.Background()
	svc := newTestService()

	first, err := svc.CreateRequirement(ctx, RequirementInput{
		Title:    "为表单增加必填项校验",
		Body:     "提交时校验必填字段并给出错误提示",
		Source:   "dashboard",
		Tags:     []string{"表单", "校验"},
		Priority: "P0",
	}, "admin")
	if err != nil {
		t.Fatalf("create first: %v", err)
	}
	if first.Status != StatusPlanned || len(first.Plan) != 4 {
		t.Fatalf("expected 4-step plan, got status=%s steps=%d", first.Status, len(first.Plan))
	}
	done, err := svc.Run(ctx, first.ID, "admin")
	if err != nil {
		t.Fatalf("run first: %v", err)
	}
	if done.Status != StatusDone {
		t.Fatalf("expected done, got %s (%s)", done.Status, done.BlockReason)
	}
	if done.HealAttempts != 1 {
		t.Fatalf("expected one bounded self-heal, got %d", done.HealAttempts)
	}
	skills, err := svc.Skills(ctx)
	if err != nil || len(skills) != 1 {
		t.Fatalf("expected 1 distilled skill, got %v, err=%v", skills, err)
	}
	if skills[0].Name != "solo-form-validation" {
		t.Fatalf("unexpected skill name %s", skills[0].Name)
	}
	content := getWorkspaceFile(mustState(t, svc), skills[0].Path)
	if !strings.Contains(content, "name: solo-form-validation") {
		t.Fatalf("skill content missing frontmatter at %s: %s", skills[0].Path, content)
	}

	learn, err := svc.Feedback(ctx, first.ID, FeedbackInput{Rating: 2, Comment: "修正：错误提示要定位到字段", Actor: "admin"})
	if err != nil {
		t.Fatalf("feedback: %v", err)
	}
	if !learn.AppliedToSkill {
		t.Fatal("expected corrective feedback to be applied to skill")
	}
	skills, _ = svc.Skills(ctx)
	if skills[0].Version != 2 || len(skills[0].Lessons) != 2 {
		t.Fatalf("expected skill v2 with self-heal + feedback lessons, got v%d lessons=%v",
			skills[0].Version, skills[0].Lessons)
	}
	// Harness²-style provenance: each lesson carries its execution evidence.
	if !strings.Contains(skills[0].Lessons[0], "自修记录（证据：需求 ") &&
		!strings.Contains(skills[0].Lessons[0], "（证据：需求 "+first.ID) {
		t.Fatalf("self-heal lesson missing evidence provenance: %q", skills[0].Lessons[0])
	}
	if !strings.Contains(skills[0].Lessons[1], "用户反馈 2/5") {
		t.Fatalf("feedback lesson missing evidence provenance: %q", skills[0].Lessons[1])
	}
	if skills[0].Cue == "" || !strings.Contains(skills[0].Cue, "表单") {
		t.Fatalf("derived cue missing: %q", skills[0].Cue)
	}
	content = getWorkspaceFile(mustState(t, svc), skills[0].Path)
	if !strings.Contains(content, "经验教训") || !strings.Contains(content, "定位到字段") ||
		!strings.Contains(content, "适用线索（cue）") {
		t.Fatalf("lesson/cue not written back to SKILL.md: %s", content)
	}

	second, err := svc.CreateRequirement(ctx, RequirementInput{
		Title:  "复用表单校验流程增加格式校验与错误提示",
		Body:   "沿用必填项校验，补充格式校验",
		Source: "im",
		From:   "@wecom-user",
	}, "admin")
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if len(second.MatchedSkills) == 0 || second.MatchedSkills[0] != "solo-form-validation" {
		t.Fatalf("expected skill reuse match, got %v", second.MatchedSkills)
	}
	done2, err := svc.Run(ctx, second.ID, "admin")
	if err != nil || done2.Status != StatusDone {
		t.Fatalf("run second: %v status=%s", err, done2.Status)
	}
	skills, _ = svc.Skills(ctx)
	if skills[0].ReuseCount != 1 {
		t.Fatalf("expected reuseCount=1, got %d", skills[0].ReuseCount)
	}
	overview, err := svc.Overview(ctx)
	if err != nil || overview.Stats.Done != 2 || overview.Stats.Reuses != 1 || overview.Stats.Learning < 2 {
		t.Fatalf("unexpected overview: %+v err=%v", overview, err)
	}
}

func mustState(t *testing.T, svc *Service) *State {
	t.Helper()
	st, err := svc.Store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestDemoAndIMIntakeAndValidation(t *testing.T) {
	svc := newTestService()
	ctx := context.Background()
	result, err := svc.Demo(ctx, "admin")
	if err != nil {
		t.Fatalf("demo: %v", err)
	}
	if result.SkillVersion < 2 || result.ReuseCount < 1 || result.LearningCount < 3 {
		t.Fatalf("unexpected demo result: %+v", result)
	}
	if _, err := svc.CreateRequirement(ctx, RequirementInput{Title: "   "}, "admin"); err == nil {
		t.Fatal("expected error for empty title")
	}
	if _, err := svc.CreateRequirement(ctx, RequirementInput{Title: "x", Source: "evil"}, "admin"); err == nil {
		t.Fatal("expected error for bad source")
	}
}

func TestHandlerAuthAndRoutes(t *testing.T) {
	svc := newTestService()
	h := NewHandler(svc)
	call := func(method, path string, body any, ctx context.Context) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader).WithContext(ctx)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		switch path {
		case "/api/v1/enterprise/solo-dev/overview":
			h.Overview(rec, req)
		case "/api/v1/enterprise/solo-dev/intake":
			h.Intake(rec, req)
		case "/api/v1/enterprise/solo-dev/demo":
			h.Demo(rec, req)
		default:
			t.Fatalf("unhandled path %s", path)
		}
		return rec
	}
	if rec := call("GET", "/api/v1/enterprise/solo-dev/overview", nil, context.Background()); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", rec.Code)
	}
	if rec := call("POST", "/api/v1/enterprise/solo-dev/demo", nil, context.Background()); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 unauth write, got %d", rec.Code)
	}
	rec := call("POST", "/api/v1/enterprise/solo-dev/intake", map[string]any{
		"source": "im", "from": "@lazy", "text": "请为表单增加必填项校验\n缺少字段时显示错误提示",
	}, adminContext())
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var reqReq Requirement
	_ = json.Unmarshal(rec.Body.Bytes(), &reqReq)
	if reqReq.Source != "im" || reqReq.From != "@lazy" || !strings.Contains(reqReq.Title, "表单") {
		t.Fatalf("unexpected intake result: %+v", reqReq)
	}
	if rec := call("POST", "/api/v1/enterprise/solo-dev/demo", nil, adminContext()); rec.Code != http.StatusOK {
		t.Fatalf("expected demo 200, got %d: %s", rec.Code, rec.Body.String())
	}
}
