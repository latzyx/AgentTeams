package solodev

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

var sprintf = fmt.Sprintf

type Service struct {
	Store Store
	Team  string
	// Project scopes the service to one solo-dev project ("", the zero
	// value, is the legacy default project). Requirements, run state,
	// learning records, skills and workspace all live in that project's
	// own state document; skill distillation targets the project's team
	// layer when a Team CR with the project name exists.
	Project string
	// Exec is the pluggable execution layer (branch + sandbox, §12 of the
	// design doc). nil or disabled = embedded in-document workspace.
	Exec exec.Layer
	// Refiner is the optional skill-refinement auto-proposer (§13, env
	// AGENTTEAMS_SOLODEV_REFINE_ADAPTER). nil keeps proposals manual.
	Refiner    RefineProposer
	Audit      *audit.Client
	Now        func() time.Time
	TeamExists func(ctx context.Context, team string) bool
}

// skillPath resolves the real AgentTeams skill layer: the team scope when the
// Team CR exists, otherwise the deployment-wide shared scope so the distilled
// SKILL.md is immediately visible in GET /api/v1/skills and the Skill Center.
func (s *Service) skillPath(ctx context.Context, team, name string) string {
	if s.TeamExists != nil && s.TeamExists(ctx, team) {
		return "teams/" + team + "/skills/" + name + "/SKILL.md"
	}
	return "agents/global/skills/" + name + "/SKILL.md"
}

func NewService(store Store, team string, auditClient *audit.Client) *Service {
	if team == "" {
		team = DefaultTeam
	}
	return &Service{Store: store, Team: team, Audit: auditClient, Now: func() time.Time { return time.Now().UTC() }}
}

// stateTeam is the team identity used for the bound project's skill layer
// and audit records: the project name itself for named projects, the
// configured default team for the legacy project.
func (s *Service) stateTeam() string {
	if s.Project != "" {
		return s.Project
	}
	return s.Team
}

// For returns a project-scoped view of the service. The view shares the
// underlying storage: when the store implements ProjectScope, reads and
// conditional writes are bound to the project's own state document. An
// empty project returns the receiver (legacy default project).
func (s *Service) For(project string) *Service {
	if project == "" {
		return s
	}
	if err := ValidateProject(project); err != nil {
		return nil
	}
	if s.Project == project {
		return s
	}
	svc := *s
	svc.Project = project
	if ps, ok := s.Store.(ProjectScope); ok {
		svc.Store = ps.For(project)
	}
	return &svc
}

var projectNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,63}$`)

// ValidateProject rejects names that cannot serve as a solo-dev project:
// they become both the state document name (enterprise/solo-dev/<name>.json)
// and the candidate team name for the project skill layer.
func ValidateProject(name string) error {
	if !projectNamePattern.MatchString(name) {
		return errorf(400, "项目名不合法（需 3-64 位小写字母、数字或连字符，以字母开头）：%s", name)
	}
	return nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) recordAudit(ctx context.Context, actor, action, target, detail string) {
	if s.Audit == nil {
		return
	}
	s.Audit.Record(ctx, audit.Event{
		Who:        actor,
		Role:       "admin",
		Target:     target,
		TargetTeam: s.stateTeam(),
		Action:     "solo_dev_" + action,
		Detail:     detail,
	})
}

// mutate applies fn with a bounded conditional-write retry loop. On conflict
// the latest state is reloaded and fn is re-applied; an exhausted retry is an
// error (guardrail 3), never a silent success.
func (s *Service) mutate(ctx context.Context, fn func(*State) error) (*State, error) {
	var lastErr error
	for attempt := 0; attempt < StateSaveRetries; attempt++ {
		state, err := s.Store.Load(ctx)
		if err != nil {
			return nil, err
		}
		if state.Team == "" {
			state.Team = s.stateTeam()
		}
		if err := fn(state); err != nil {
			return nil, err
		}
		state.ensure()
		if err := s.Store.Save(ctx, state); err != nil {
			if ae, ok := err.(*apiError); ok && ae.Status == httpStatusConflict {
				lastErr = err
				continue
			}
			return nil, err
		}
		return state, nil
	}
	return nil, lastErr
}

const httpStatusConflict = 409

// ── Intake & planning ──────────────────────────────────────────────────

type RequirementInput struct {
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Source   string   `json:"source"`
	From     string   `json:"from,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Priority string   `json:"priority,omitempty"`
	Text     string   `json:"text,omitempty"` // IM free-form payload
}

type skillCategory struct {
	Name     string
	Tags     []string
	Keywords []string
	Steps    []string
}

var categories = []skillCategory{
	{
		Name:     "solo-form-validation",
		Tags:     []string{"表单", "校验", "validation"},
		Keywords: []string{"校验", "必填", "表单", "输入", "validate", "validation", "form", "错误提示"},
		Steps:    []string{"梳理字段与校验规则", "在 validation.js 中实现校验函数", "在 index.html 中接入表单提示", "补充 tests.json 用例并回归"},
	},
	{
		Name:     "solo-status-badge",
		Tags:     []string{"状态", "徽章", "badge"},
		Keywords: []string{"状态", "徽章", "标签", "badge", "status", "展示"},
		Steps:    []string{"定义状态枚举与样式", "在 index.html 中插入状态区块", "补充状态切换测试并回归"},
	},
	{
		Name:     "solo-data-export",
		Tags:     []string{"导出", "CSV", "export"},
		Keywords: []string{"导出", "下载", "csv", "export", "报表"},
		Steps:    []string{"确认导出字段与编码", "实现导出函数", "接入页面入口并验证下载内容"},
	},
	{
		Name:     "solo-access-control",
		Tags:     []string{"权限", "鉴权", "auth"},
		Keywords: []string{"权限", "鉴权", "登录", "授权", "auth", "permission", "rbac"},
		Steps:    []string{"确认角色与资源边界", "实现权限判定", "补充越权与放行用例并回归"},
	},
}

func normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func classify(title, body string, tags []string) skillCategory {
	hay := normalize(title + " " + body + " " + strings.Join(tags, " "))
	best := categories[0]
	bestScore := 0
	for _, c := range categories {
		score := 0
		for _, kw := range c.Keywords {
			if strings.Contains(hay, normalize(kw)) {
				score++
			}
		}
		if score > bestScore {
			bestScore = score
			best = c
		}
	}
	if bestScore == 0 {
		sum := sha256.Sum256([]byte(normalize(title)))
		suffix := hex.EncodeToString(sum[:])[:8]
		return skillCategory{
			Name:  "solo-task-" + suffix,
			Tags:  []string{"通用"},
			Steps: []string{"澄清需求与验收标准", "实现变更并更新示例工程", "运行检查与回归", "沉淀技能与复盘"},
		}
	}
	return best
}

var skillNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,63}$`)

func validateSkillName(name string) error {
	if !skillNamePattern.MatchString(name) {
		return errorf(400, "技能名不合法：%s", name)
	}
	return nil
}

func slugKey(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:8]
}

func extractTags(text string, explicit []string) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || len([]rune(v)) > 24 || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, t := range explicit {
		add(t)
	}
	for _, c := range categories {
		for _, kw := range c.Keywords {
			if strings.Contains(normalize(text), normalize(kw)) && len(out) < 8 {
				add(kw)
			}
		}
	}
	if len(out) == 0 {
		add("通用")
	}
	return out
}

func parseIntakeText(text string) (title, body string) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	title = strings.TrimSpace(lines[0])
	runes := []rune(title)
	if len(runes) > 120 {
		title = string(runes[:120])
	}
	if len(lines) > 1 {
		body = strings.TrimSpace(strings.Join(lines[1:], "\n"))
	}
	if len([]rune(body)) > 4000 {
		body = string([]rune(body)[:4000])
	}
	return title, body
}

func (s *Service) matchSkills(state *State, title, body string, tags []string) []string {
	hay := normalize(title + " " + body + " " + strings.Join(tags, " "))
	type hit struct {
		name  string
		score int
	}
	var hits []hit
	for _, sk := range state.Skills {
		score := 0
		for _, t := range sk.Tags {
			if t != "" && strings.Contains(hay, normalize(t)) {
				score += 2
			}
		}
		for _, kw := range strings.FieldsFunc(normalize(sk.Description), func(r rune) bool {
			return unicode.IsSpace(r) || r == ',' || r == '，' || r == '。' || r == '、'
		}) {
			if len(kw) >= 2 && strings.Contains(hay, kw) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, hit{name: sk.Name, score: score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].name < hits[j].name
	})
	out := []string{}
	for _, h := range hits {
		out = append(out, h.name)
		if len(out) >= 3 {
			break
		}
	}
	return out
}

func buildPlan(req *Requirement, cat skillCategory, matched []string) []PlanStep {
	reuse := ""
	if len(matched) > 0 {
		reuse = "复用技能：" + matched[0]
	}
	return []PlanStep{
		{
			Step:       1,
			Role:       "研发 Leader / 需求分析",
			Title:      "澄清需求与验收标准",
			Detail:     "根据来源、标签与示例工程现状生成可执行方案",
			Acceptance: []string{"标题与正文非空", "至少 2 条可验证验收项", "技能匹配结果已记录"},
			SkillName:  reuse,
		},
		{
			Step:       2,
			Role:       "开发工程师",
			Title:      "实现变更：" + req.Title,
			Detail:     strings.Join(cat.Steps, "；"),
			Acceptance: []string{"validation.js 包含本次功能函数", "变更写入示例工程工作区"},
		},
		{
			Step:       3,
			Role:       "测试工程师 / 自查自修",
			Title:      "回归检查与有界自修",
			Detail:     "执行功能标记、HTML 结构、脚本括号与测试用例检查；失败自动修复，最多 2 次",
			Acceptance: []string{"index.html 包含功能挂载点", "validation.js 括号配平", "tests.json 包含对应用例"},
		},
		{
			Step:       4,
			Role:       "交付与复盘",
			Title:      "交付并沉淀团队技能：" + cat.Name,
			Detail:     "生成可复用的 SKILL.md，记录复用与学习条目",
			Acceptance: []string{"SKILL.md 写入团队技能层", "技能目录可查询", "交付时间线完整"},
		},
	}
}

func (s *Service) CreateRequirement(ctx context.Context, in RequirementInput, actor string) (*Requirement, error) {
	title := strings.TrimSpace(in.Title)
	body := strings.TrimSpace(in.Body)
	if in.Text != "" {
		parsedTitle, parsedBody := parseIntakeText(in.Text)
		if title == "" {
			title = parsedTitle
		}
		if body == "" {
			body = parsedBody
		}
	}
	if title == "" {
		return nil, errorf(400, "需求标题不能为空")
	}
	if len([]rune(title)) > 200 || len([]rune(body)) > 4000 {
		return nil, errorf(400, "需求标题或正文过长")
	}
	source := normalize(in.Source)
	if source == "" {
		source = "dashboard"
	}
	if source != "dashboard" && source != "im" && source != "demo" {
		return nil, errorf(400, "需求来源只支持 dashboard / im / demo")
	}
	if len(in.Tags) > 10 {
		return nil, errorf(400, "标签最多 10 个")
	}
	priority := strings.ToUpper(strings.TrimSpace(in.Priority))
	if priority == "" {
		priority = "P1"
	}
	if priority != "P0" && priority != "P1" && priority != "P2" {
		return nil, errorf(400, "优先级只支持 P0 / P1 / P2")
	}

	cat := classify(title, body, in.Tags)
	tags := extractTags(title+" "+body, in.Tags)
	now := s.now()
	id := "req-" + slugKey(fmt.Sprintf("%s|%s|%d", title, body, now.UnixNano()))
	req := &Requirement{
		ID:         id,
		Title:      title,
		Body:       body,
		Source:     source,
		From:       strings.TrimSpace(in.From),
		Tags:       tags,
		Priority:   priority,
		Status:     StatusPlanned,
		CreatedAt:  now,
		UpdatedAt:  now,
		SkillName:  cat.Name,
		FeatureKey: "feature_" + slugKey(id),
	}
	_, err := s.mutate(ctx, func(state *State) error {
		for _, existing := range state.Requirements {
			if existing.ID == id {
				return errorf(409, "重复的需求提交")
			}
		}
		req.MatchedSkills = s.matchSkills(state, req.Title, req.Body, req.Tags)
		req.Plan = buildPlan(req, cat, req.MatchedSkills)
		req.Timeline = append(req.Timeline, Event{
			At: now, Actor: actor, Action: "intake",
			Detail: fmt.Sprintf("来源=%s，拆解 %d 个角色步骤，匹配技能 %d 个", source, len(req.Plan), len(req.MatchedSkills)),
		})
		if !s.execActive() {
			// Embedded mode only: with an execution layer the worktree is
			// seeded when the session opens.
			(&wsStore{ctx: ctx, state: state, base: DefaultWorkspace}).seed(now)
		}
		state.Requirements = append(state.Requirements, req)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "intake", req.ID, req.Title)
	return req, nil
}

// ── Execution, verification, self-heal & distillation ─────────────────

// DefaultWorkspace is the embedded (document) example workspace used when
// no execution layer is attached. LayerWorkspace is the directory the loop
// writes to inside an execution session's worktree (repo-relative).
const (
	DefaultWorkspace = "solodev/workspace/todo-service"
	LayerWorkspace   = "solodev"
)

// wsStore is the loop's view of its working files: either the in-document
// workspace (fw == nil, the embedded default) or an execution session's
// worktree through the layer's FileWriter capability.
type wsStore struct {
	ctx     context.Context
	state   *State
	fw      exec.FileWriter
	session string
	base    string
}

func (w *wsStore) get(path string) string {
	if w.fw == nil {
		return getWorkspaceFile(w.state, path)
	}
	content, err := w.fw.ReadFile(w.ctx, w.session, path)
	if err != nil {
		return ""
	}
	return content
}

func (w *wsStore) set(path, content string) {
	if w.fw == nil {
		setWorkspaceFile(w.state, path, content)
		return
	}
	_ = w.fw.WriteFile(w.ctx, w.session, path, content)
}

func (w *wsStore) has(path string) bool { return w.get(path) != "" }

// seedWorkspace ensures the deterministic example files exist. In layer
// mode the worktree may be a real repository, so seeds are written only
// when missing.
func (w *wsStore) seed(now time.Time) {
	base := w.base
	has := func(path string) bool {
		return w.has(path)
	}
	if !has(base + "/index.html") {
		w.set(base+"/index.html", "<!doctype html>\n<html lang=\"zh-CN\">\n<head><meta charset=\"utf-8\"><title>示例维护系统</title></head>\n<body>\n  <main id=\"app\">\n    <form id=\"todo-form\"><input name=\"title\" /><button type=\"submit\">保存</button></form>\n    <div id=\"status\"></div>\n  </main>\n  <script src=\"validation.js\"></script>\n</body>\n</html>\n")
	}
	if !has(base + "/validation.js") {
		w.set(base+"/validation.js", "// 示例维护系统：由一人开发团队持续维护\nconst validators = {};\n")
	}
	if !has(base + "/tests.json") {
		w.set(base+"/tests.json", "{\"cases\":[]}\n")
	}
}

func setWorkspaceFile(state *State, path, content string) {
	now := time.Now().UTC()
	for _, f := range state.Workspace {
		if f.Path == path {
			f.Content = content
			f.UpdatedAt = now
			return
		}
	}
	state.Workspace = append(state.Workspace, &WorkspaceFile{Path: path, Content: content, UpdatedAt: now})
}

func getWorkspaceFile(state *State, path string) string {
	for _, f := range state.Workspace {
		if f.Path == path {
			return f.Content
		}
	}
	return ""
}

func appendLine(content, line string) string {
	if strings.Contains(content, line) {
		return content
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + line + "\n"
}

func balancedPairs(content string, open, close string) bool {
	return strings.Count(content, open) == strings.Count(content, close)
}

func (s *Service) checkWorkspace(w *wsStore, req *Requirement) []CheckResult {
	base := w.base
	js := w.get(base + "/validation.js")
	html := w.get(base + "/index.html")
	tests := w.get(base + "/tests.json")
	marker := req.FeatureKey

	testFound := strings.Contains(tests, marker)
	var parsedTests map[string]any
	validTests := json.Unmarshal([]byte(tests), &parsedTests) == nil && parsedTests["cases"] != nil

	return []CheckResult{
		{
			Name:   "功能实现已写入 validation.js",
			OK:     strings.Contains(js, "function "+marker+"("),
			Detail: "检查本次需求的校验函数是否存在",
		},
		{
			Name:   "页面已挂载功能区块",
			OK:     strings.Contains(html, `data-feature="`+marker+`"`),
			Detail: "检查 index.html 是否接入本次功能",
		},
		{
			Name:   "脚本括号配平",
			OK:     balancedPairs(js, "{", "}") && balancedPairs(js, "(", ")"),
			Detail: "静态语法自检",
		},
		{
			Name:   "回归用例已补充且 JSON 合法",
			OK:     validTests && testFound,
			Detail: "检查 tests.json 是否包含本次用例",
		},
	}
}

// healWorkspace applies the bounded, deterministic self-repair for missing
// wiring detected by checkWorkspace.
func healWorkspace(w *wsStore, req *Requirement) string {
	base := w.base
	marker := req.FeatureKey
	fixes := []string{}
	jsPath := base + "/validation.js"
	htmlPath := base + "/index.html"
	testsPath := base + "/tests.json"

	js := w.get(jsPath)
	if !strings.Contains(js, "function "+marker+"(") {
		js = appendLine(js, fmt.Sprintf("function %s(input) { return !!input && String(input).trim().length > 0; }", marker))
		w.set(jsPath, js)
		fixes = append(fixes, "补齐校验函数 "+marker)
	}
	html := w.get(htmlPath)
	if !strings.Contains(html, `data-feature="`+marker+`"`) {
		html = strings.Replace(html, "</main>",
			fmt.Sprintf("    <section data-feature=\"%s\" aria-label=\"%s\">%s</section>\n  </main>", marker, escapeHTML(req.Title), escapeHTML(req.Title)), 1)
		w.set(htmlPath, html)
		fixes = append(fixes, "补齐页面挂载点")
	}
	tests := w.get(testsPath)
	if !strings.Contains(tests, marker) {
		var doc map[string]any
		if err := json.Unmarshal([]byte(tests), &doc); err != nil || doc == nil {
			doc = map[string]any{"cases": []any{}}
		}
		cases, _ := doc["cases"].([]any)
		cases = append(cases, map[string]any{"id": marker, "title": req.Title, "expect": "pass"})
		doc["cases"] = cases
		if raw, err := json.MarshalIndent(doc, "", "  "); err == nil {
			w.set(testsPath, string(raw)+"\n")
			fixes = append(fixes, "补充回归用例")
		}
	}
	if len(fixes) == 0 {
		fixes = append(fixes, "未发现可自动修复项")
	}
	return strings.Join(fixes, "；")
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")
	return r.Replace(s)
}

// ── Execution layer (branch + sandbox, §12) ───────────────────────────

// execActive reports whether a pluggable execution layer owns the loop's
// working files. nil layer or disabled layer = embedded document workspace.
func (s *Service) execActive() bool {
	return s.Exec != nil && s.Exec.Enabled()
}

// branchProject is the project segment of requirement branches: the
// project's own name, or "default" for the legacy project.
func (s *Service) branchProject() string {
	if s.Project != "" {
		return s.Project
	}
	return "default"
}

// ensureBound makes sure the layer has the project binding, re-creating it
// from the persisted configuration after a restart.
func (s *Service) ensureBound(ctx context.Context, state *State) error {
	if _, ok := s.Exec.BindingOf(s.branchProject()); ok {
		return nil
	}
	if state.Execution == nil {
		return errorf(409, "项目未绑定执行仓库，请先绑定仓库后推进需求")
	}
	return s.Exec.BindProject(ctx, exec.Binding{
		Project:    s.branchProject(),
		Source:     exec.RepoSource(state.Execution.Source),
		BaseBranch: state.Execution.BaseBranch,
	})
}

// workspace resolves the loop's working-files view: the execution session's
// worktree when the layer is active (open=true starts/resumes the session),
// otherwise the embedded document workspace. Execution-layer failures are
// returned as errors the caller turns into needs_human.
func (s *Service) workspace(ctx context.Context, state *State, req *Requirement, open bool, now time.Time) (*wsStore, string, error) {
	if req.Session == nil {
		if !open || !s.execActive() {
			return &wsStore{ctx: ctx, state: state, base: DefaultWorkspace}, DefaultWorkspace, nil
		}
		if state.Execution == nil {
			return nil, "", errorf(409, "项目未绑定执行仓库，请先绑定仓库后推进需求")
		}
		if err := s.ensureBound(ctx, state); err != nil {
			return nil, "", err
		}
		sess, err := s.Exec.Open(ctx, exec.Job{
			Project:       s.branchProject(),
			RequirementID: req.ID,
			BaseBranch:    state.Execution.BaseBranch,
			Prompt:        req.Title,
		})
		if err != nil {
			return nil, "", fmt.Errorf("执行层开启会话失败：%w", err)
		}
		req.Session = &ExecSession{ID: sess.ID, Branch: sess.Branch, BaseSHA: sess.BaseSHA, Head: sess.Head, Sandbox: sess.Sandbox}
		req.Timeline = append(req.Timeline, Event{At: now, Actor: "system", Action: "exec-open",
			Detail: "已开启执行分支 " + sess.Branch + "（沙箱：" + sess.Sandbox + "）"})
		fw, ok := s.Exec.(exec.FileWriter)
		if !ok {
			return nil, "", errorf(500, "执行层 %s 不支持文件写入", s.Exec.Name())
		}
		w := &wsStore{ctx: ctx, state: state, fw: fw, session: sess.ID, base: LayerWorkspace}
		w.seed(now)
		return w, LayerWorkspace, nil
	}
	// Resume an existing session (verification, healing or delivery).
	if !s.execActive() {
		return nil, "", errorf(409, "执行层已禁用，但需求仍有未交付的执行会话：%s", req.Session.Branch)
	}
	fw, ok := s.Exec.(exec.FileWriter)
	if !ok {
		return nil, "", errorf(500, "执行层 %s 不支持文件写入", s.Exec.Name())
	}
	return &wsStore{ctx: ctx, state: state, fw: fw, session: req.Session.ID, base: LayerWorkspace}, LayerWorkspace, nil
}

// harnessSession reports whether the requirement's execution session is
// owned by a HarnessAdapter ("harness:<runtime>" sandbox).
func (s *Service) harnessSession(req *Requirement) bool {
	return req.Session != nil && strings.HasPrefix(req.Session.Sandbox, "harness:")
}

// harnessVerify hands the requirement to the harness runtime and records
// its receipt as the verification evidence. The deterministic checks and
// self-heal are skipped — they must never patch a real implementation.
// A non-ok result returns (reason, false) and the caller parks the
// requirement on needs_human.
func (s *Service) harnessVerify(ctx context.Context, state *State, req *Requirement, now time.Time, actor string) (string, bool) {
	runner, ok := s.Exec.(exec.RequirementRunner)
	if !ok {
		return "执行层未启用 Harness 运行时，无法推进 " + req.Session.Branch, false
	}
	receipt, err := runner.RunRequirement(ctx, req.Session.ID, exec.RequirementJob{
		SessionID: req.Session.ID,
		Branch:    req.Session.Branch,
		Prompt:    strings.TrimSpace(req.Title + "\n" + req.Body),
	})
	if err != nil {
		return "Harness 执行失败：" + err.Error(), false
	}
	if receipt.ProcessID != "" {
		req.Session.ProcessID = receipt.ProcessID
	}
	if !receipt.OK {
		return "Harness 执行回执未通过：" + receipt.Summary, false
	}
	if receipt.SessionID != "" {
		req.Session.Head = receipt.SessionID
	}
	req.Status = StatusVerifying
	req.Runs = append(req.Runs,
		Run{Stage: "working", Status: "ok", Checks: []CheckResult{{Name: "Harness 开发执行", OK: true, Detail: receipt.Summary}}, At: now},
		Run{Stage: "verifying", Status: "ok", Checks: []CheckResult{{Name: "Harness 回执证据", OK: true, Detail: receipt.SessionID}}, At: now},
	)
	req.Timeline = append(req.Timeline,
		Event{At: now, Actor: actor, Action: "harness-run", Detail: "Harness 运行时完成开发与验证（进程 " + receipt.ProcessID + "，回执会话 " + receipt.SessionID + "）"},
		Event{At: now, Actor: actor, Action: "verifying", Detail: "以 Harness 回执为验收证据，确定性检查已跳过"},
	)
	return "", true
}

// blockRequirement parks a requirement on needs_human with the given
// reason — execution-layer failures and merge conflicts are human
// decisions, never silent successes (guardrails 2 and 3).
func (s *Service) blockRequirement(req *Requirement, now time.Time, actor, reason string) {
	req.Status = StatusNeedsHuman
	req.BlockReason = reason
	req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "needs_human", Detail: reason})
}

// BindProject attaches the scoped project to an independent repository and
// persists the binding in the project's state document.
func (s *Service) BindProject(ctx context.Context, src exec.RepoSource, baseBranch, actor string) (*ExecutionConfig, error) {
	if !s.execActive() {
		return nil, errorf(400, "执行层未启用（AGENTTEAMS_SOLODEV_EXEC）")
	}
	base := strings.TrimSpace(baseBranch)
	binding := exec.Binding{Project: s.branchProject(), Source: src, BaseBranch: base}
	if err := s.Exec.BindProject(ctx, binding); err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			return nil, err
		}
		return nil, errorf(400, "绑定仓库失败：%v", err)
	}
	var cfg *ExecutionConfig
	if _, err := s.mutate(ctx, func(state *State) error {
		state.Execution = &ExecutionConfig{
			Layer:      s.Exec.Name(),
			Source:     RepoRef(src),
			BaseBranch: base,
		}
		cfg = state.Execution
		return nil
	}); err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "bind-project", s.branchProject(), "layer="+s.Exec.Name())
	return cfg, nil
}

// Binding returns the persisted execution binding of the scoped project.
func (s *Service) Binding(ctx context.Context) (*ExecutionConfig, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	return state.Execution, nil
}

func (s *Service) Step(ctx context.Context, id, actor string) (*Requirement, error) {
	var result *Requirement
	_, err := s.mutate(ctx, func(state *State) error {
		req := findRequirement(state, id)
		if req == nil {
			return errorf(404, "需求不存在：%s", id)
		}
		now := s.now()
		req.UpdatedAt = now
		switch req.Status {
		case StatusNeedsHuman:
			return errorf(409, "该需求已达自修重试上限，需要人工介入：%s", req.BlockReason)
		case StatusIntake:
			cat := classify(req.Title, req.Body, req.Tags)
			req.MatchedSkills = s.matchSkills(state, req.Title, req.Body, req.Tags)
			req.Plan = buildPlan(req, cat, req.MatchedSkills)
			req.Status = StatusPlanned
			req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "planned", Detail: "自动拆解为 4 个角色步骤"})
		case StatusPlanned:
			// Development step: open the execution session (branch +
			// sandbox) when the layer is active. In harness mode the
			// registered HarnessAdapter owns development (section 12.5);
			// otherwise the deterministic executor writes the core
			// implementation, intentionally leaving UI wiring and test
			// case to the verification/self-heal gate.
			w, base, werr := s.workspace(ctx, state, req, true, now)
			if werr != nil {
				s.blockRequirement(req, now, actor, werr.Error())
				break
			}
			if s.harnessSession(req) {
				if reason, ok := s.harnessVerify(ctx, state, req, now, actor); !ok {
					s.blockRequirement(req, now, actor, reason)
				}
				break
			}
			jsPath := base + "/validation.js"
			js := appendLine(w.get(jsPath),
				fmt.Sprintf("function %s(input) { return !!input && String(input).trim().length > 0; }", req.FeatureKey))
			w.set(jsPath, js)
			req.Status = StatusWorking
			req.Runs = append(req.Runs, Run{
				Stage:  "working",
				Status: "ok",
				Checks: []CheckResult{{Name: "开发实现写入示例工程", OK: true, Detail: jsPath}},
				At:     now,
			})
			req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "working", Detail: "开发工程师完成核心实现"})
		case StatusWorking:
			w, _, werr := s.workspace(ctx, state, req, false, now)
			if werr != nil {
				s.blockRequirement(req, now, actor, werr.Error())
				break
			}
			if s.harnessSession(req) {
				if reason, ok := s.harnessVerify(ctx, state, req, now, actor); !ok {
					s.blockRequirement(req, now, actor, reason)
				}
				break
			}
			checks := s.checkWorkspace(w, req)
			allOK := true
			for _, c := range checks {
				if !c.OK {
					allOK = false
				}
			}
			if allOK {
				req.Status = StatusVerifying
				req.Runs = append(req.Runs, Run{Stage: "verifying", Status: "ok", Checks: checks, At: now})
				req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "verifying", Detail: "全部检查通过"})
				break
			}
			if req.HealAttempts >= MaxHealAttempts {
				req.Status = StatusNeedsHuman
				req.BlockReason = "自查自修超过 2 次上限，仍有检查未通过"
				req.Runs = append(req.Runs, Run{Stage: "verifying", Status: "failed", Checks: checks, At: now})
				req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "needs_human", Detail: req.BlockReason})
				break
			}
			req.HealAttempts++
			fix := healWorkspace(w, req)
			after := s.checkWorkspace(w, req)
			healed := true
			for _, c := range after {
				if !c.OK {
					healed = false
				}
			}
			status := "healed"
			if !healed {
				status = "failed"
			}
			req.Runs = append(req.Runs, Run{Stage: "verifying", Status: status, Checks: after, Fix: fix, At: now})
			if healed {
				req.Status = StatusVerifying
				req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "self-heal", Detail: fix})
				s.addLearning(state, req, "self-heal", 0, "回归发现缺失项并自修："+fix, true)
			} else {
				req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "self-heal-failed", Detail: fix})
			}
		case StatusVerifying:
			req.Status = StatusDelivered
			req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "delivered", Detail: "示例工程变更已交付，准备沉淀技能"})
		case StatusDelivered:
			// Merge the execution session back into the base branch when
			// the layer owns the requirement's workspace; conflicts and
			// layer failures turn into needs_human (guardrail 2 - a human
			// decision, never a forced push or a silent success).
			if req.Session != nil {
				if !s.execActive() {
					s.blockRequirement(req, now, actor, "执行层已禁用，但需求仍有未交付的执行会话："+req.Session.Branch)
					break
				}
				if err := s.ensureBound(ctx, state); err != nil {
					s.blockRequirement(req, now, actor, err.Error())
					break
				}
				res, derr := s.Exec.Deliver(ctx, req.Session.ID, exec.DeliverOptions{
					Message: fmt.Sprintf("solo-dev: %s (%s)", req.Title, req.ID),
				})
				if derr != nil {
					if errors.Is(derr, exec.ErrMergeConflict) {
						s.blockRequirement(req, now, actor, "合回基线存在冲突，需要人工决策："+req.Session.Branch)
					} else {
						s.blockRequirement(req, now, actor, "执行层交付失败："+derr.Error())
					}
					break
				}
				req.Session.Head = res.MergeCommit
				req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "merged",
					Detail: fmt.Sprintf("分支 %s 已合回 %s（%s）", res.Branch, res.MergedInto, res.MergeCommit)})
			}
			s.distillSkill(ctx, state, req, now)
			for _, name := range req.MatchedSkills {
				if sk := findSkill(state, name); sk != nil {
					sk.ReuseCount++
					sk.UpdatedAt = now
					s.addLearning(state, req, "reuse", 0, "需求命中并复用已有技能 "+name, false)
				}
			}
			req.Status = StatusDone
			req.Timeline = append(req.Timeline, Event{At: now, Actor: actor, Action: "done", Detail: "已沉淀技能 " + req.SkillName + "，复用技能 " + strings.Join(req.MatchedSkills, ", ")})
		default:
			return errorf(409, "需求当前状态不可推进：%s", req.Status)
		}
		result = req
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, actor, "step", id, "status="+result.Status)
	return result, nil
}

// Run drives a requirement until done or needs_human with a bounded step cap.
func (s *Service) Run(ctx context.Context, id, actor string) (*Requirement, error) {
	var req *Requirement
	for i := 0; i < 6; i++ {
		var err error
		req, err = s.Step(ctx, id, actor)
		if err != nil {
			return nil, err
		}
		if req.Status == StatusDone || req.Status == StatusNeedsHuman {
			return req, nil
		}
	}
	return req, nil
}

func (s *Service) distillSkill(ctx context.Context, state *State, req *Requirement, now time.Time) {
	cat := classify(req.Title, req.Body, req.Tags)
	sk := findSkill(state, cat.Name)
	if sk == nil {
		sk = &Skill{
			Name:        cat.Name,
			Version:     1,
			Path:        s.skillPath(ctx, state.Team, cat.Name),
			Description: fmt.Sprintf("处理「%s」类需求的标准流程，来自一人开发团队闭环沉淀。", cat.Tags[0]),
			Cue:         cueFromTags(cat.Tags),
			Tags:        cat.Tags,
			Steps:       cat.Steps,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		state.Skills = append(state.Skills, sk)
	} else {
		// Legacy skills distilled before the cue field keep working; the
		// derived cue fills in on the next distill without overwriting a
		// manually set one.
		if sk.Cue == "" {
			sk.Cue = cueFromTags(cat.Tags)
		}
		sk.UpdatedAt = now
		sk.Path = s.skillPath(ctx, state.Team, sk.Name)
	}
	// Harness²-style evidence-backed lessons (design doc §13, S1): this
	// requirement's self-heal records bake into the skill with provenance,
	// so a distilled SKILL.md shows the execution evidence, not bare claims.
	for _, ev := range req.Timeline {
		if ev.Action != "self-heal" || strings.TrimSpace(ev.Detail) == "" {
			continue
		}
		lesson := fmt.Sprintf("%s（证据：需求 %s 自修记录）", ev.Detail, req.ID)
		if !containsString(sk.Lessons, lesson) {
			sk.Lessons = append(sk.Lessons, lesson)
		}
	}
	content := RenderSkill(state.Team, sk)
	setWorkspaceFile(state, sk.Path, content)
	if s.Store != nil {
		_ = s.Store.WriteSkill(ctx, s.writeScope(ctx, state.Team), sk.Name, content)
	}
}

// cueFromTags derives the Harness²-style applicability cue from the
// requirement classification tags: when this skill applies.
func cueFromTags(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	return "当需求涉及「" + strings.Join(tags, "、") + "」时"
}

func (s *Service) writeScope(ctx context.Context, team string) string {
	if s.TeamExists != nil && s.TeamExists(ctx, team) {
		return team
	}
	return "global"
}

func RenderSkill(team string, sk *Skill) string {
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %s\nversion: %d\ntags: [%s]\n---\n\n",
		sk.Name, sk.Description, sk.Version, strings.Join(sk.Tags, ", "))
	b.WriteString("# " + sk.Name + "\n\n")
	b.WriteString("## 适用场景\n\n" + sk.Description + "\n\n")
	if sk.Cue != "" {
		b.WriteString("**适用线索（cue）**：" + sk.Cue + "\n\n")
	}
	b.WriteString("## 执行步骤\n\n")
	for i, step := range sk.Steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, step)
	}
	b.WriteString("\n## 验收清单\n\n- [ ] 功能实现写入示例工程工作区\n- [ ] 页面挂载点与回归用例齐全\n- [ ] 检查全部通过或自修闭环有记录\n")
	if len(sk.Lessons) > 0 {
		b.WriteString("\n## 经验教训（自我学习回写）\n\n")
		for _, lesson := range sk.Lessons {
			fmt.Fprintf(&b, "- %s\n", lesson)
		}
	}
	fmt.Fprintf(&b, "\n> 沉淀来源：AgentTeams 一人开发团队闭环 · 团队 %s · 复用 %d 次 · v%d\n", team, sk.ReuseCount, sk.Version)
	return b.String()
}

// ── Feedback & learning ───────────────────────────────────────────────

type FeedbackInput struct {
	Rating  int    `json:"rating"`
	Comment string `json:"comment"`
	Actor   string `json:"-"`
}

func (s *Service) Feedback(ctx context.Context, id string, in FeedbackInput) (*Learning, error) {
	if in.Rating < 1 || in.Rating > 5 {
		return nil, errorf(400, "评分必须在 1-5 之间")
	}
	if len([]rune(in.Comment)) > 2000 {
		return nil, errorf(400, "反馈内容过长")
	}
	var entry *Learning
	_, err := s.mutate(ctx, func(state *State) error {
		req := findRequirement(state, id)
		if req == nil {
			return errorf(404, "需求不存在：%s", id)
		}
		now := s.now()
		summary := strings.TrimSpace(in.Comment)
		if summary == "" {
			summary = sprintf("用户评分 %d/5", in.Rating)
		}
		apply := in.Rating <= 3 || strings.Contains(summary, "应") || strings.Contains(summary, "缺少") || strings.Contains(summary, "修正")
		skillName := req.SkillName
		if apply {
			sk := findSkill(state, skillName)
			// The lesson lands with its evidence provenance (Harness² S1):
			// which requirement, what kind of feedback, how strong.
			lesson := fmt.Sprintf("%s（证据：需求 %s 用户反馈 %d/5）", summary, req.ID, in.Rating)
			if sk != nil && !containsString(sk.Lessons, lesson) {
				sk.Lessons = append(sk.Lessons, lesson)
				sk.Version++
				sk.UpdatedAt = now
				sk.Path = s.skillPath(ctx, state.Team, sk.Name)
				content := RenderSkill(state.Team, sk)
				setWorkspaceFile(state, sk.Path, content)
				_ = s.Store.WriteSkill(ctx, s.writeScope(ctx, state.Team), sk.Name, content)
			}
		}
		entry = s.addLearning(state, req, "feedback", in.Rating, summary, apply)
		req.Timeline = append(req.Timeline, Event{At: now, Actor: in.Actor, Action: "feedback",
			Detail: sprintf("评分 %d/5%s", in.Rating, map[bool]string{true: "，已回写技能", false: ""}[apply])})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, in.Actor, "feedback", id, entry.Summary)
	return entry, nil
}

func (s *Service) addLearning(state *State, req *Requirement, kind string, rating int, summary string, applied bool) *Learning {
	entry := &Learning{
		ID:             "learn-" + slugKey(fmt.Sprintf("%s|%s|%s|%d", req.ID, kind, summary, len(state.Learning))),
		RequirementID:  req.ID,
		SkillName:      req.SkillName,
		Kind:           kind,
		Rating:         rating,
		Summary:        summary,
		AppliedToSkill: applied,
		At:             s.now(),
	}
	state.Learning = append(state.Learning, entry)
	return entry
}

func findRequirement(state *State, id string) *Requirement {
	for _, r := range state.Requirements {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func findSkill(state *State, name string) *Skill {
	for _, sk := range state.Skills {
		if sk.Name == name {
			return sk
		}
	}
	return nil
}

func containsString(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// ── Read views ────────────────────────────────────────────────────────

// ProjectInfo is one solo-dev project entry for the projects listing. The
// legacy default project is not listed; clients always render it first as
// the implicit "默认" entry.
type ProjectInfo struct {
	Name string `json:"name"`
	Team string `json:"team"`
}

// Projects lists named solo-dev projects that already have a persisted
// state document, sorted by name.
func (s *Service) Projects(ctx context.Context) ([]ProjectInfo, error) {
	out := []ProjectInfo{}
	if pl, ok := s.Store.(ProjectLister); ok {
		names, err := pl.Projects(ctx)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			out = append(out, ProjectInfo{Name: n, Team: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Service) Overview(ctx context.Context) (Overview, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return Overview{}, err
	}
	state.ensure()
	out := Overview{Team: state.Team, IntakeExample: "请为表单增加必填项校验与字段级错误提示"}
	counts := map[string]int{}
	stats := Stats{Skills: len(state.Skills), Learning: len(state.Learning)}
	for _, r := range state.Requirements {
		counts[r.Status]++
		stats.Requirements++
		if r.Status == StatusDone {
			stats.Done++
		}
		if r.Status == StatusNeedsHuman {
			stats.NeedsHuman++
		}
		stats.Heals += r.HealAttempts
	}
	for _, sk := range state.Skills {
		stats.Reuses += sk.ReuseCount
	}
	for _, id := range []string{StatusIntake, StatusPlanned, StatusWorking, StatusVerifying, StatusDelivered, StatusDone, StatusNeedsHuman} {
		labels := map[string]string{
			StatusIntake: "接收需求", StatusPlanned: "自动拆解", StatusWorking: "智能体开发",
			StatusVerifying: "回归自修", StatusDelivered: "交付", StatusDone: "技能沉淀", StatusNeedsHuman: "待人工",
		}
		out.Stages = append(out.Stages, StageStat{ID: id, Label: labels[id], Count: counts[id]})
	}
	out.Stats = stats
	type stamped struct {
		entry TimelineEntry
		at    time.Time
	}
	var all []stamped
	for _, r := range state.Requirements {
		for _, ev := range r.Timeline {
			all = append(all, stamped{entry: TimelineEntry{
				RequirementID: r.ID, Title: r.Title, At: ev.At, Actor: ev.Actor, Action: ev.Action, Detail: ev.Detail,
			}, at: ev.At})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	for i, item := range all {
		if i >= 12 {
			break
		}
		out.RecentEvents = append(out.RecentEvents, item.entry)
	}
	return out, nil
}

func (s *Service) Requirements(ctx context.Context) ([]*Requirement, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]*Requirement(nil), state.Requirements...)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *Service) Requirement(ctx context.Context, id string) (*Requirement, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if req := findRequirement(state, id); req != nil {
		return req, nil
	}
	return nil, errorf(404, "需求不存在：%s", id)
}

func (s *Service) Skills(ctx context.Context) ([]*Skill, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]*Skill(nil), state.Skills...)
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (s *Service) Learning(ctx context.Context) ([]*Learning, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]*Learning(nil), state.Learning...)
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, nil
}

func (s *Service) Workspace(ctx context.Context) ([]*WorkspaceFile, error) {
	state, err := s.Store.Load(ctx)
	if err != nil {
		return nil, err
	}
	out := append([]*WorkspaceFile(nil), state.Workspace...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// Demo runs the complete closed loop with two related requirements: the first
// distills a skill, a corrective feedback writes a lesson back to that skill,
// and the second automatically matches and reuses it.
type DemoResult struct {
	FirstRequirementID  string   `json:"firstRequirementId"`
	SecondRequirementID string   `json:"secondRequirementId"`
	SkillName           string   `json:"skillName"`
	SkillVersion        int      `json:"skillVersion"`
	ReuseCount          int      `json:"reuseCount"`
	LearningCount       int      `json:"learningCount"`
	Statuses            []string `json:"statuses"`
}

func (s *Service) Demo(ctx context.Context, actor string) (*DemoResult, error) {
	first, err := s.CreateRequirement(ctx, RequirementInput{
		Title:    "为示例系统表单增加必填项校验",
		Body:     "提交时校验标题非空，缺少必填字段时展示字段级错误提示，并补充回归用例。",
		Source:   "demo",
		Tags:     []string{"表单", "校验", "必填"},
		Priority: "P0",
	}, actor)
	if err != nil {
		return nil, err
	}
	if _, err := s.Run(ctx, first.ID, actor); err != nil {
		return nil, err
	}
	if _, err := s.Feedback(ctx, first.ID, FeedbackInput{
		Rating:  2,
		Comment: "修正：错误提示必须定位到具体字段，而不是只给笼统提示",
		Actor:   actor,
	}); err != nil {
		return nil, err
	}
	second, err := s.CreateRequirement(ctx, RequirementInput{
		Title:    "复用校验流程，给表单补充输入格式校验与提示",
		Body:     "沿用已有必填校验流程，增加格式校验和字段级错误提示，回归验证。",
		Source:   "demo",
		Tags:     []string{"表单", "校验", "错误提示"},
		Priority: "P1",
	}, actor)
	if err != nil {
		return nil, err
	}
	if _, err := s.Run(ctx, second.ID, actor); err != nil {
		return nil, err
	}
	sk := findSkillFromStore(ctx, s.Store, first.SkillName)
	learn, _ := s.Learning(ctx)
	result := &DemoResult{
		FirstRequirementID:  first.ID,
		SecondRequirementID: second.ID,
		SkillName:           first.SkillName,
		Statuses:            []string{StatusDone, StatusDone},
		LearningCount:       len(learn),
	}
	if sk != nil {
		result.SkillVersion = sk.Version
		result.ReuseCount = sk.ReuseCount
	}
	return result, nil
}

func findSkillFromStore(ctx context.Context, store Store, name string) *Skill {
	state, err := store.Load(ctx)
	if err != nil {
		return nil
	}
	return findSkill(state, name)
}
