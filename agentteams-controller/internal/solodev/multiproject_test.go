package solodev

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// conflictOnceStore injects exactly one 409 conditional-write conflict per
// store instance, deterministically exercising the engine's bounded
// reload-and-retry loop (guardrail 3) without wall-clock flakiness.
type conflictOnceStore struct {
	inner Store
	mu    sync.Mutex
	fired bool
}

func (s *conflictOnceStore) Load(ctx context.Context) (*State, error) {
	return s.inner.Load(ctx)
}

func (s *conflictOnceStore) Save(ctx context.Context, st *State) error {
	s.mu.Lock()
	fire := !s.fired
	s.fired = true
	s.mu.Unlock()
	if fire {
		return errorf(httpStatusConflict, "注入的并发冲突")
	}
	return s.inner.Save(ctx, st)
}

func (s *conflictOnceStore) WriteSkill(ctx context.Context, scope, name, content string) error {
	return s.inner.WriteSkill(ctx, scope, name, content)
}

// alwaysConflictStore always conflicts: an exhausted retry must surface as
// an error, never a silent success (guardrail 3).
type alwaysConflictStore struct{}

func (alwaysConflictStore) Load(context.Context) (*State, error) { return newState(), nil }
func (alwaysConflictStore) Save(context.Context, *State) error {
	return errorf(httpStatusConflict, "并发修改")
}
func (alwaysConflictStore) WriteSkill(context.Context, string, string, string) error { return nil }

// TestMultiProjectIsolation pins that each project keeps its own requirement
// pool, skills, learning records and overview, and that the legacy default
// project never sees named-project data (and vice versa).
func TestMultiProjectIsolation(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore(), DefaultTeam, nil)

	web := svc.For("web")
	if web == nil || web.Project != "web" {
		t.Fatalf("expected scoped service for web")
	}
	api := svc.For("api")
	def := svc.For("")
	if def != svc {
		t.Fatal("empty project must return the receiver for legacy compatibility")
	}
	if svc.For("Bad_Name") != nil {
		t.Fatal("expected invalid project name to be rejected")
	}

	webReq, err := web.CreateRequirement(ctx, RequirementInput{
		Title: "为 web 项目表单增加必填项校验", Body: "校验必填字段并给出错误提示", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create web req: %v", err)
	}
	apiReq, err := api.CreateRequirement(ctx, RequirementInput{
		Title: "为 api 项目补充权限校验", Body: "权限 鉴权 登录", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create api req: %v", err)
	}

	webReqs, err := web.Requirements(ctx)
	if err != nil || len(webReqs) != 1 || webReqs[0].ID != webReq.ID {
		t.Fatalf("web pool leaked: %v err=%v", webReqs, err)
	}
	defReqs, _ := def.Requirements(ctx)
	if len(defReqs) != 0 {
		t.Fatalf("default project saw named-project requirement: %v", defReqs)
	}
	if _, err := def.Requirement(ctx, webReq.ID); err == nil {
		t.Fatal("default project resolved a web requirement id")
	}
	if _, err := api.Requirement(ctx, webReq.ID); err == nil {
		t.Fatal("api project resolved a web requirement id")
	}

	// Run both to distill skills and verify pools and learning stay separate.
	if _, err := web.Run(ctx, webReq.ID, "admin"); err != nil {
		t.Fatalf("run web: %v", err)
	}
	if _, err := api.Run(ctx, apiReq.ID, "admin"); err != nil {
		t.Fatalf("run api: %v", err)
	}
	webSkills, _ := web.Skills(ctx)
	apiSkills, _ := api.Skills(ctx)
	if len(webSkills) != 1 || webSkills[0].Name != "solo-form-validation" {
		t.Fatalf("web skills: %v", webSkills)
	}
	if len(apiSkills) != 1 || apiSkills[0].Name != "solo-access-control" {
		t.Fatalf("api skills: %v", apiSkills)
	}
	webLearn, _ := web.Learning(ctx)
	apiLearn, _ := api.Learning(ctx)
	if len(webLearn) != 1 || len(apiLearn) != 1 {
		t.Fatalf("learning leaked across projects: web=%d api=%d", len(webLearn), len(apiLearn))
	}
	if webLearn[0].ID == apiLearn[0].ID {
		t.Fatal("learning ids must be scoped per project")
	}

	ovWeb, err := web.Overview(ctx)
	if err != nil || ovWeb.Stats.Done != 1 {
		t.Fatalf("web overview: %+v err=%v", ovWeb, err)
	}
	if ovWeb.Team != "web" {
		t.Fatalf("project overview must carry the project team, got %q", ovWeb.Team)
	}
	ovDef, _ := def.Overview(ctx)
	if ovDef.Team != DefaultTeam || ovDef.Stats.Requirements != 0 {
		t.Fatalf("default overview: %+v", ovDef)
	}

	projects, err := svc.Projects(ctx)
	if err != nil || len(projects) != 2 || projects[0].Name != "api" || projects[1].Name != "web" {
		t.Fatalf("projects listing: %+v err=%v", projects, err)
	}
}

// TestMultiProjectConcurrentCreates pins same-project concurrency with
// OSS-shaped conditional writes (per-document ETag emulation): two writers
// racing on one project's document never lose an update — the loser of the
// race reloads and retries within the bounded loop and both requirements
// persist.
func TestMultiProjectConcurrentCreates(t *testing.T) {
	ctx := context.Background()
	root := &genRoot{base: NewMemoryStore(), gen: map[string]int64{}, snap: map[string]int64{}}
	svc := NewService(root.For("web"), DefaultTeam, nil)

	const n = 2
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, err := svc.CreateRequirement(ctx, RequirementInput{
				Title: fmt.Sprintf("并发需求 %d：表单校验", i), Body: "校验", Source: "dashboard",
			}, "admin")
			if req != nil {
				ids[i] = req.ID
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent create %d failed: %v", i, err)
		}
		if ids[i] == "" || seen[ids[i]] {
			t.Fatalf("missing or duplicate id for create %d", i)
		}
		seen[ids[i]] = true
	}
	reqs, _ := svc.Requirements(ctx)
	if len(reqs) != n {
		t.Fatalf("lost updates: %d requirements persisted, want %d", len(reqs), n)
	}
}

// TestCreateRetriesAfterInjectedConflict deterministically exercises the
// bounded reload-and-retry path: the first Save is rejected with 409, the
// engine reloads and re-applies, and the requirement still lands.
func TestCreateRetriesAfterInjectedConflict(t *testing.T) {
	ctx := context.Background()
	base := NewMemoryStore()
	svc := NewService(base, DefaultTeam, nil)
	svc.Store = &conflictOnceStore{inner: base}

	req, err := svc.CreateRequirement(ctx, RequirementInput{
		Title: "冲突后重试的需求", Body: "校验", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create after injected conflict: %v", err)
	}
	reqs, _ := svc.Requirements(ctx)
	if len(reqs) != 1 || reqs[0].ID != req.ID {
		t.Fatalf("requirement not persisted after retry: %v", reqs)
	}
}

// TestConflictExhaustionIsLoud pins that a permanently conflicting document
// surfaces an error instead of pretending success (guardrail 3).
func TestConflictExhaustionIsLoud(t *testing.T) {
	svc := NewService(alwaysConflictStore{}, DefaultTeam, nil)
	if _, err := svc.CreateRequirement(context.Background(), RequirementInput{
		Title: "不会成功的需求", Source: "dashboard",
	}, "admin"); err == nil {
		t.Fatal("expected exhausted retries to surface an error")
	}
}

// TestMultiProjectSkillLayerFollowsTeamCR pins the skill distillation rule:
// a project with a matching Team CR distills into teams/<project>/skills/,
// without one it falls back to the deployment-wide shared layer.
func TestMultiProjectSkillLayerFollowsTeamCR(t *testing.T) {
	ctx := context.Background()

	withTeam := NewService(NewMemoryStore(), DefaultTeam, nil).For("web")
	withTeam.TeamExists = func(_ context.Context, team string) bool { return team == "web" }
	req, err := withTeam.CreateRequirement(ctx, RequirementInput{
		Title: "为表单增加必填项校验", Body: "校验必填字段", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := withTeam.Run(ctx, req.ID, "admin"); err != nil {
		t.Fatalf("run: %v", err)
	}
	skills, _ := withTeam.Skills(ctx)
	if len(skills) != 1 || skills[0].Path != "teams/web/skills/solo-form-validation/SKILL.md" {
		t.Fatalf("expected project team skill layer, got %+v", skills)
	}

	noTeam := NewService(NewMemoryStore(), DefaultTeam, nil).For("api")
	noTeam.TeamExists = func(_ context.Context, _ string) bool { return false }
	req2, err := noTeam.CreateRequirement(ctx, RequirementInput{
		Title: "为表单增加必填项校验", Body: "校验必填字段", Source: "dashboard",
	}, "admin")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := noTeam.Run(ctx, req2.ID, "admin"); err != nil {
		t.Fatalf("run: %v", err)
	}
	skills2, _ := noTeam.Skills(ctx)
	if len(skills2) != 1 || skills2[0].Path != "agents/global/skills/solo-form-validation/SKILL.md" {
		t.Fatalf("expected shared fallback layer, got %+v", skills2)
	}
}

// TestMultiProjectDefaultDocCompat pins legacy-document compatibility: the
// default project keeps enterprise/solo-dev.json with Team=solo-dev-team,
// named projects get their own key and team identity.
func TestMultiProjectDefaultDocCompat(t *testing.T) {
	root := NewMemoryStore()
	svc := NewService(root, DefaultTeam, nil)
	ctx := context.Background()
	if _, err := svc.CreateRequirement(ctx, RequirementInput{Title: "默认项目需求 表单", Body: "校验"}, "admin"); err != nil {
		t.Fatalf("create default: %v", err)
	}
	defState, err := svc.Store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if defState.Team != DefaultTeam {
		t.Fatalf("default doc team drifted: %q", defState.Team)
	}

	webStore := root.For("web")
	webState, err := webStore.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if webState.Team != "web" {
		t.Fatalf("project doc team: %q", webState.Team)
	}
	fresh, err := root.For("fresh-proj").Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Requirements) != 0 {
		t.Fatalf("fresh project pool not empty: %v", fresh.Requirements)
	}
}

// TestStateKeyFor pins the document layout contract.
func TestStateKeyFor(t *testing.T) {
	if got := StateKeyFor(""); got != "enterprise/solo-dev.json" {
		t.Fatalf("legacy key drifted: %q", got)
	}
	if got := StateKeyFor("web"); got != "enterprise/solo-dev/web.json" {
		t.Fatalf("project key drifted: %q", got)
	}
}

// genRoot is a ProjectScope store whose conditional-write generations are
// per document, mirroring per-key ETags in OSS: a commit to one project's
// document must never block another project's save.
type genRoot struct {
	base *MemoryStore
	mu   sync.Mutex
	gen  map[string]int64
	snap map[string]int64
}

func (r *genRoot) For(project string) Store {
	return &genStore{root: r, base: r.base.For(project), project: project}
}

type genStore struct {
	root    *genRoot
	base    Store
	project string
}

func (s *genStore) Load(ctx context.Context) (*State, error) {
	// Reading the bytes and taking the generation snapshot is one atomic
	// step, mirroring an ETag-bound read: the snapshot must describe
	// exactly the bytes returned.
	s.root.mu.Lock()
	defer s.root.mu.Unlock()
	st, err := s.base.Load(ctx)
	if err != nil {
		return nil, err
	}
	s.root.snap[s.project] = s.root.gen[s.project]
	return st, nil
}

func (s *genStore) Save(ctx context.Context, st *State) error {
	// The conditional check and the write are one atomic step, mirroring
	// an If-Match PUT: no writer can pass the check on a stale snapshot.
	s.root.mu.Lock()
	defer s.root.mu.Unlock()
	if s.root.snap[s.project] != s.root.gen[s.project] {
		return errorf(httpStatusConflict, "并发修改")
	}
	s.root.gen[s.project]++
	return s.base.Save(ctx, st)
}

func (s *genStore) WriteSkill(ctx context.Context, scope, name, content string) error {
	return s.base.WriteSkill(ctx, scope, name, content)
}

func TestMultiProjectConflictsScopedAcrossProjects(t *testing.T) {
	ctx := context.Background()
	g := &genRoot{base: NewMemoryStore(), gen: map[string]int64{}, snap: map[string]int64{}}

	alpha := g.For("alpha")
	beta := g.For("beta")

	stA, err := alpha.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := alpha.Save(ctx, stA); err != nil {
		t.Fatalf("alpha first save: %v", err)
	}
	// alpha committed; beta's own snapshot is untouched by that commit.
	stB, err := beta.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := beta.Save(ctx, stB); err != nil {
		t.Fatalf("beta save blocked by alpha's commit: %v", err)
	}
	// Within one project a stale snapshot still conflicts.
	stA2, _ := alpha.Load(ctx)
	g.mu.Lock()
	g.gen["alpha"]++ // simulated concurrent writer on alpha's document
	g.mu.Unlock()
	if err := alpha.Save(ctx, stA2); err == nil {
		t.Fatal("stale same-project snapshot must conflict")
	}
}
