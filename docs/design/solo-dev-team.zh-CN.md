# 一人开发团队闭环案例（Solo Dev Team）

状态：P0 已实现  
API：`/api/v1/enterprise/solo-dev/*`  
入口：Dashboard「工作进展 → 工作台 → 一人团队」  
演示：`POST /api/v1/enterprise/solo-dev/demo`

## 1. 问题

一个人维护一套系统时，需求从 IM 或看板进来后，要自己做拆解、开发、回归、部署、写操作手册，还要把踩过的坑记住——下次同类需求仍从零开始。AgentTeams 已有任务协作、技能中心、IM 接入与多源同步底座，但缺少一条把「一个人 + 一个智能体团队」串成可持续闭环的产品化路径：需求进来之后，谁接单、怎么验证、怎么沉淀成技能、下次怎么复用，都没有可演示、可复用的端到端案例。

出处：lazy-zyx 在 g-agentteams#365 的原话：「继续优化完善需求，UI和功能，做一个一人开发团队的案例出来吧，主要是接收需求，维护系统，形成对应的skil,自我学习」。

## 2. 目标

1. 一个人作为团队主管，从 Dashboard 或 IM 提交需求，系统自动拆解为角色任务并匹配已有技能。
2. 智能体团队按「接单 → 执行 → 回归 → 交付」推进，失败时记录原因并自查自修（有界重试）。
3. 每次交付自动沉淀一份真实的团队技能包（`SKILL.md`），可在技能中心查看与分发。
4. 用户反馈（评分、纠错）被提炼为经验条目并回写到技能内容；下一次同类需求自动命中并复用该技能，命中次数与复用效果可追踪。
5. 提供一键演示闭环，示例需求到复用全程可在本地部署真实跑通。

## 3. 这次不做什么

| 不做的项 | 原因 |
|---|---|
| 自动向真实 LLM 模型下派代码修改并合并 PR | 依赖外部模型额度与真实仓库凭据；本案例先把可验证的编排、自修、技能沉淀与学习闭环做实，LLM 任务通过现有任务/房间机制接入 |
| 替换现有权限中心或技能中心 | 复用 L1/L2/L3 权限与 `teams/<team>/skills/` 团队技能层，避免双套治理 |
| 新建一套 IM 通道 | 复用现有 IM 接入与多源数据同步；只增加一个统一的需求接收入口 |
| 自动部署任意生产环境 | 演示与维护目标是受控的示例工程与本地部署，危险命令需显式配置 |

## 4. 用户故事

1. 作为团队主管（唯一的人类成员），我想把一条需求从 Dashboard 或 IM 发进来，自动得到角色拆解与验收清单，这样我不用手写任务卡。
2. 作为团队主管，我想看到每次执行的检查项、失败原因和自修记录，这样我只在真正需要决策时介入。
3. 作为团队主管，我想让交付结果自动变成一份可分发给 Agent 的 `SKILL.md`，这样同类活下次直接复用。
4. 作为团队主管，我想给交付打低分并写一句纠正，系统把教训回写进技能，这样越用越顺。
5. 作为团队主管，我想一键运行演示，看到「示例需求 → 接单 → 交付 → 沉淀 skill → 命中复用」全过程，这样可以直接给别人展示。

异常与边界：输入为空或超长要 400；自修重试有上限（最多 2 次），耗尽后标记 `needs_human` 而不是假装成功；并发写入用 ETag 条件写，冲突返 409。

## 5. 需求

### P0（必须有）

- **P0-1 需求接入**：`POST /api/v1/enterprise/solo-dev/requirements` 接收 Dashboard 表单；`POST /api/v1/enterprise/solo-dev/intake` 接收 IM/同步来源文本（含 `source`、`from`、`text`）。自动提取标题、正文、标签、来源。
- **P0-2 自动拆解**：按「分析 → 开发 → 回归 → 交付复盘」四步生成角色任务与验收项，并给出已沉淀技能的匹配结果（关键词/标签重叠打分）。
- **P0-3 执行与自查自修**：`POST /requirements/{id}/step` 推进一个阶段，运行真实检查（必填验收项、示例工程文件与校验规则、技能包格式）；检查失败时自动执行受限修复并重试，最多 2 次，耗尽则进入 `needs_human` 并给出原因。
- **P0-4 技能沉淀**：交付时生成 `SKILL.md` 并写入对象存储；`solo-dev-team` Team CR 存在时落团队技能层 `teams/<team>/skills/<skill-name>/SKILL.md`，否则落部署共享层 `agents/global/skills/<skill-name>/SKILL.md`，保证 `GET /api/v1/skills` 与技能中心立即可见、可分发；闭环状态里记录技能名、版本、路径、适用场景、步骤与坑点。
- **P0-5 自我学习与复用**：`POST /requirements/{id}/feedback` 接收评分与评论；低分或纠正生成学习条目并把「经验教训」回写到技能 `SKILL.md`（版本递增）；新需求自动命中技能，交付后累加复用次数。
- **P0-6 一键演示**：`POST /demo` 跑通两条同类需求（第一条沉淀技能，第二条命中复用），返回需求 ID、技能名、复用次数与学习条目。
- **P0-7 UI**：侧栏新增「一人团队」，展示闭环流程图、需求列表与详情（计划/检查/自修/技能/反馈）、技能沉淀、自我学习、IM 接入演示与一键运行演示。

### P1（最好有）

- 将拆解后的角色任务直接投递到指定 Matrix 团队房间，由真实 Agent 接管执行。
- 在技能卡片上提供一键分发到指定 Worker（复用现有技能分发 API）。
- 把 IM 入站消息通过现有 IM 路由自动回调 `/intake`。

### P2（以后再说）

- 用 LLM 做需求拆解与经验抽象，替代当前的规则模板。
- 跨团队经验联邦与技能推荐排序学习。

## 6. 怎么算成功

- 一键演示从点击到展示「技能已沉淀 + 第二条需求命中复用」全程无手工步骤，接口返回 200 且两条需求状态均为 `done`。
- `GET /api/v1/skills?team=<team>` 能查到演示沉淀出的技能包。
- 提交一条带纠正的反馈后，`GET /learning` 新增条目且对应技能 `SKILL.md` 内容包含该教训、版本号递增。
- 前端 typecheck / lint / test 与后端 `go test ./...` 全部通过，本地部署浏览器里能打开并操作。

## 7. 状态机与数据契约

```
intake → planned → working → verifying → delivered → done
                     ↑___________|  (check failed → self-heal, ≤2 retries)
                                                  ↘ needs_human (retries exhausted)
```

状态文档持久化在对象存储（ETag 条件写，冲突 409，无对象存储时回退内存）。默认项目沿用 `enterprise/solo-dev.json`；命名项目各自一份文档 `enterprise/solo-dev/<project>.json`，条件写与 409 冲突按项目文档隔离（见第 11 节）：

```json
{
  "version": 1,
  "team": "solo-dev-team",
  "requirements": [{
    "id": "req-...", "title": "...", "body": "...", "source": "dashboard|im|demo",
    "from": "...", "tags": ["..."], "status": "done", "priority": "P1",
    "createdAt": "...", "updatedAt": "...", "matchedSkills": ["..."], "skillName": "...",
    "plan": [{"step": 1, "role": "研发 Leader", "title": "...", "acceptance": ["..."]}],
    "runs": [{"stage": "verifying", "status": "ok|failed|healed", "checks": [{"name":"...","ok":true,"detail":"..."}], "fix": "...", "at": "..."}],
    "timeline": [{"at":"...","actor":"...","event":"...","detail":"..."}]
  }],
  "skills": [{"name":"...","version":1,"path":"teams/.../SKILL.md","description":"...","tags":[],"lessons":[],"reuseCount":0,"createdAt":"...","updatedAt":"..."}],
  "learning": [{"id":"...","requirementId":"...","skillName":"...","kind":"feedback|self-heal|reuse","rating":2,"summary":"...","appliedToSkill":true,"at":"..."}],
  "workspace": [{"path":"solodev/workspace/...","content":"...","updatedAt":"..."}]
}
```

### API

| 方法与路径 | 说明 |
|---|---|
| `GET /api/v1/enterprise/solo-dev/overview` | 汇总统计、闭环阶段、团队名、最近动态 |
| `GET /api/v1/enterprise/solo-dev/requirements` | 需求列表（按创建时间倒序） |
| `POST /api/v1/enterprise/solo-dev/requirements` | 提交需求并自动拆解 |
| `POST /api/v1/enterprise/solo-dev/intake` | IM / 同步来源统一接入（文本自动提取） |
| `GET /api/v1/enterprise/solo-dev/requirements/{id}` | 需求详情 |
| `POST /api/v1/enterprise/solo-dev/requirements/{id}/step` | 推进一步（执行检查与有界自修） |
| `POST /api/v1/enterprise/solo-dev/requirements/{id}/run` | 连续推进至交付（一键执行） |
| `POST /api/v1/enterprise/solo-dev/requirements/{id}/feedback` | 提交评分与纠正，触发学习回写 |
| `GET /api/v1/enterprise/solo-dev/skills` | 沉淀技能目录 |
| `GET /api/v1/enterprise/solo-dev/learning` | 学习记录 |
| `GET /api/v1/enterprise/solo-dev/workspace` | 维护中的示例工程文件 |
| `POST /api/v1/enterprise/solo-dev/demo` | 一键运行端到端演示闭环 |

权限：沿 enterprise 统一认证；读取对已认证用户开放，写入要求 L1 管理员（与 `sync-sources` 等治理写操作同档）。所有写操作写审计事件。

## 8. 验收标准（假如 / 当 / 那么）

- 假如主管在 Dashboard 提交一条需求，那么系统生成 4 个角色步骤、验收清单和技能匹配结果，`status=planned`。
- 假如执行检查时发现示例工程缺少目标实现，那么系统执行受限自修并重试；成功则记录 `healed` 与修复内容，超过 2 次则 `status=needs_human` 并给出原因。
- 假如需求交付，那么对应技能层（团队存在时为 `teams/<team>/skills/<name>/SKILL.md`，否则为 `agents/global/skills/<name>/SKILL.md`）在对象存储中可读，`GET /api/v1/skills`（或 `?team=<team>`）返回该技能。
- 假如主管提交 `rating<=3` 且带纠正的反馈，那么学习记录新增一条，技能 `SKILL.md` 增加「经验教训」段落且 `version` 递增。
- 假如随后提交包含同一关键词的新需求，那么 `matchedSkills` 包含上一轮沉淀的技能，交付后 `reuseCount >= 1`。
- 假如 IM Webhook 发送 `{"source":"im","from":"@user","text":"..."}`，那么生成一条 `source=im` 的需求。

## 9. 演示脚本

1. 打开 `http://127.0.0.1:13000/` → 「工作进展 → 工作台 → 一人团队」。
2. 点击「一键运行演示闭环」，观察闭环图计数变化、两条需求从 `intake` 到 `done`、第一条沉淀出技能、第二条显示「复用技能」。
3. 在第一条需求上给出评分 2 与纠正意见，切到「自我学习」查看经验条目与技能版本递增。
4. 在「IM 接入」页签用示例 curl 或页面「模拟 IM 提需求」发送一条文本，确认生成 `source=im` 的需求。
5. 到「资产中心 → 技能」查看沉淀出的团队技能包。

## 10. 待定问题

- 是否把 P1「直接向 Matrix 团队房间下派任务」作为下一期默认行为？（由 lazy-zyx 拍板；当前先保留闭环编排与真实技能沉淀。）

## 11. 多项目支持（g-agentteams#409 选型 A：多项目改造，g-agentteams#412 实现）

一人团队闭环支持多个项目并存，需求池、运行状态、学习记录、技能与示例工程全部按项目隔离。出处：lazy-zyx 在 g-agentteams#409 的选择：「一人团队多项目支持怎么做：A：多项目改造」。

### 11.1 数据布局

| 对象 | 默认项目（兼容存量） | 命名项目 |
|---|---|---|
| 状态文档 | `enterprise/solo-dev.json`（不变） | `enterprise/solo-dev/<project>.json` |
| 需求池 / 学习记录 / 工作区 | 各自独立，互不可见 | 各自独立，互不可见 |
| 文档内 `team` 字段 | `solo-dev-team`（不变） | 项目名本身 |
| 技能沉淀层 | 既有规则不变 | Team CR `<project>` 存在时 `teams/<project>/skills/<name>/SKILL.md`；不存在时共享层 `agents/global/skills/<name>/SKILL.md`（沿用 `TeamExists` 检查） |

- 项目名规则：`^[a-z][a-z0-9-]{2,63}$`（3-64 位小写字母、数字、连字符，字母开头），不合法返回 400。
- 项目文档在首次写入时创建；`GET projects` 通过枚举 `enterprise/solo-dev/` 前缀得出已存在的项目。
- 默认项目不在列表中单独出现，由前端固定渲染为「默认」项。
- 保留条件写 + 冲突 409：每份项目文档独立做 If-Match / If-None-Match，一个项目的并发冲突不影响其他项目；引擎重试耗尽仍按守护规则 3 报错而非静默成功。

### 11.2 API 契约

两种按项目寻址方式（可混用，路径优先）：

1. **路径式**：`/api/v1/enterprise/solo-dev/projects/{project}/…`，与旧路由一一对应（overview / requirements / requirements/{id} / step / run / feedback / intake / skills / learning / workspace / demo）。
2. **查询参数式**：旧路径 + `?project=<name>`，例如 `POST /api/v1/enterprise/solo-dev/requirements?project=web`。
3. 不带项目参数（两种形式皆可）= 默认项目，存量调用完全兼容。

| 方法与路径 | 说明 |
|---|---|
| `GET /api/v1/enterprise/solo-dev/projects` | 项目列表：`{"projects":[{"name":"web","team":"web"},…],"defaultTeam":"solo-dev-team"}`（只列已有文档的项目，按名称排序；`team` 即该项目技能沉淀的目标团队） |
| `GET /api/v1/enterprise/solo-dev/projects/{project}/overview` | 该项目汇总（`team` 字段 = 项目名） |
| `POST /api/v1/enterprise/solo-dev/projects/{project}/requirements` | 向该项目提交需求并自动拆解 |
| 其余 `{project}` 路由 | 与第 7 节表格逐一同构（把 `solo-dev/` 换成 `solo-dev/projects/{project}/`） |

权限：与既有链路一致——enterprise 统一认证，读取需登录，写入（含所有 `{project}` 路由）要求 L1 管理员，审计事件 `targetTeam` 记录项目名。跨项目访问不存在的需求 ID 返回 404，不泄露存在性。

### 11.3 前端对接说明（Dashboard 项目切换器）

1. 页面加载时先 `GET /api/v1/enterprise/solo-dev/projects`，渲染「默认」+ 返回的 `projects`；切换器当前值用一个额外状态保存，默认值为「默认」。
2. 请求时按当前选择拼 URL：选「默认」→ 走旧路径（不带参数）；选命名项目 → 推荐 `/projects/<name>/…` 路径式（也可用 `?project=<name>`）。所有列表/详情/操作接口都遵循同一规则，切换项目后整页数据（overview、requirements、skills、learning、workspace）一起刷新。
3. 新建项目入口：无需专门接口，管理员向 `POST /projects/<name>/requirements`（或 `?project=<name>`）提交首条需求即自动建立该项目；名称不合法直接 400，提示规则同上。
4. 409 处理不变：提示「状态已被并发修改，请刷新后重试」，刷新当前项目数据即可。
5. 技能中心联动：项目技能沉淀目标团队 = 返回的 `team` 字段；`GET /api/v1/skills?team=<team>` 可查该项目技能包。

### 11.4 测试覆盖

- `internal/solodev/multiproject_test.go`：项目隔离（需求/技能/学习/overview 互不可见）、并发创建不丢更新（逐文档 CAS + 有界重试）、重试耗尽报错（守护规则 3）、技能层随 Team CR 存在性切换、存量默认文档兼容（键与 `team` 字段不变）、文档键布局契约。
- `internal/server/solodev_routes_test.go`：真实 mux + 鉴权链端到端——旧路由兼容、`?project=` 与路径式、项目列表、非法项目名 400、跨项目 404、项目内 demo 闭环、写操作限管理员。

## 12. 可插拔执行层：独立仓库 + 分支 + 沙箱（g-agentteams#416，纳入 T-31）

出处：lazy-zyx 在 g-agentteams#416 的原话：「项目属于独立的，然后接收到需求开启分支和沙箱运行环境进行开发的，这个要可以直接解耦能做吗」。补充要求：①项目完全独立（独立仓库/工作区归属，不只是数据隔离）；②需求接入后自动开分支并在沙箱运行环境开发验证，交付再合回；③分支 + 沙箱执行做成可解耦、可插拔的独立执行层（与闭环编排解耦、接口化、可替换/可关闭），复用 AgentTeams 已有 worker/沙箱底座。

**结论：能做，且大部分底座已存在，只需要一层薄适配。**

### 12.1 已有底座与本设计的关系

| 已有能力 | 位置 | 在执行层中的角色 |
|---|---|---|
| Git 镜像 / 执行 worktree / 分支约定 / 观察 / diff / commit / 受保护分支 | `internal/gitbroker`（控制面适配器，凭据只引用不落盘） | 「开分支」与「提交」直接复用；分支命名扩一段：`agentteams/solodev/<project>/<reqId>` |
| Repository CR（仓库来源声明） | `api/v1beta1/repository_types.go` | 项目↔独立仓库的归属声明 |
| Worker 沙箱后端（docker / k8s pod / sandbox/SandboxSet） | `internal/backend`（`backend.Registry`） | 「沙箱运行环境」按部署形态选择；worker 挂载 worktree 开发验证 |
| 分支快照展示模型（只读，不授权） | `internal/taskbranch` | Dashboard 需求详情里的执行/变更视图 |
| 闭环编排与多项目状态文档 | `internal/solodev`（第 7、11 节） | 编排侧；只依赖执行层接口，不依赖任何实现 |

缺口（需新增）：合并回基线（Deliver）——gitbroker 目前没有 merge；执行层以 `git merge --ff-only`（必要时 merge commit）实现，冲突转 `needs_human` 交人工，绝不静默强推。

### 12.2 执行层接口契约（新增包 `internal/solodev/exec`）

```go
// Layer 是闭环编排依赖的唯一执行层抽象：可替换、可关闭。
type Layer interface {
    // Name 返回实现标识：embedded | git-sandbox | <custom>。
    Name() string
    // Enabled 为 false 时编排侧走内嵌示例工作区（等价于本层关闭）。
    Enabled() bool

    // BindProject 把项目绑定到独立仓库与工作区归属（①）。
    // Binding.Source 引用仓库来源（凭据按引用传递，不落盘）。
    BindProject(ctx context.Context, b Binding) error
    BindingOf(ctx context.Context, project string) (Binding, bool)

    // Open 在需求进入执行阶段时调用（②）：自动开分支 +
    // 准备 worktree + 启动沙箱会话。幂等：同一 reqId 重复 Open 复用。
    Open(ctx context.Context, job Job) (Session, error)

    // Observe 返回分支进度与变更（Dashboard 只读视图，
    // 复用 taskbranch.Snapshot 语义），供回归检查读取。
    Observe(ctx context.Context, sessionID string) (Observation, error)

    // Deliver 交付：提交变更并把分支合回基线；冲突返回
    // ErrMergeConflict（编排侧转 needs_human，守护规则 2）。
    Deliver(ctx context.Context, sessionID string, o DeliverOptions) (DeliverResult, error)

    // Abort 取消会话：清理 worktree 与沙箱，分支保留供排查。
    Abort(ctx context.Context, sessionID string) error
}

type Binding struct {
    Project    string           // solo-dev 项目名（默认项目段位 "default"）
    Source     RepoSource       // 仓库来源：remote URL / local-path / local-import / internal-bare（gitbroker 语义，凭据按引用）
    BaseBranch string           // 默认 "main"（gitbroker.DefaultBaseRef）
    Protected  []string         // 额外受保护分支
}
type Job struct {
    Project       string
    RequirementID string
    Branch        string   // agentteams/solodev/<project>/<reqId>
    BaseBranch    string
    Prompt        string   // 给沙箱内 Agent 运行时的开发指令
    Runtime       string   // worker 运行时，默认沿用部署默认（如 codex）
}
type Session struct {
    ID       string; Branch string; BaseSHA string; Head string
    Sandbox  string   // worker 容器 / pod 标识（backend.Registry 句柄）
}
type Observation struct {
    Dirty bool; Head string; Files []taskbranch.File
}
type DeliverOptions struct { Message string; MergeBase bool }
type DeliverResult struct { MergedInto string; MergeCommit string; Conflict bool }

// ErrMergeConflict：分支与基线冲突，需要人工决策。
var ErrMergeConflict = errors.New("exec layer: merge conflict")
```

选型与关闭：环境变量 `AGENTTEAMS_SOLODEV_EXEC` = `embedded`（默认，纯文档内示例工作区，行为与第 7 节完全一致）/ `git-sandbox`（上述底座实现）/ `off`（执行层关闭，仅编排与沉淀）。编排侧（engine.go 的 `working`/`verifying` 步骤）只调用 `Layer` 接口：`planned→working` 时 `Open`，回归检查读 `Observe`，交付时 `Deliver`；Layer 为 nil 或未启用时退回现有文档内工作区语义——这就是「解耦」的落点：接口之外零依赖，可整体替换实现或直接关掉。

项目状态文档扩展（向后兼容，仅新增可选字段）：`"execution": {"layer":"git-sandbox","repo":"<Repository CR>","baseBranch":"main"}` 与需求级 `"session": {"id","branch","baseSha","head","sandbox"}`；旧文档无此字段时行为不变。

### 12.3 交付与安全边界

- 分支命名沿用 gitbroker 受保护分支机制，`main`/`master`/`release/*` 不可作执行分支；合回只允许 `--ff-only` 或显式 merge commit，禁止 force push（守护规则：不越权、不静默覆盖）。
- 凭据只引用（仓库来源 remote URL + authRef / Repository CR），执行层不存储、不回显凭据。
- 沙箱会话归属项目（独立 worktree），交付或中止后清理 worktree；分支保留可追溯。镜像的 fetch refspec 已改写为 remote-tracking（`refs/remotes/origin/*`），后续拉取不会强推本地分支、不覆盖交付结果；基线对源仓库的同步为 best-effort fast-forward，分歧时交由合并冲突走 needs_human。
- 冲突、沙箱启动失败、超时均转 `needs_human` 并给出原因；不假装成功。

### 12.4 分期与实现状态

| 期 | 内容 | 状态 |
|---|---|---|
| P0 | `internal/solodev/exec` 接口 + `FromEnv` 选型 + Embedded 默认实现（零行为变化）+ 状态文档扩展字段（`execution` / 需求级 `session`）+ 单测 | 已实现 |
| P1 | `git-sandbox` 实现：BindProject→EnsureMirror（refspec 改写防覆盖）、Open→Prepare 建 `agentteams/solodev/<project>/<reqId>` 分支 worktree、Observe（含未提交文件）、Deliver（commit + ff-only/显式合并回基线，冲突 `ErrMergeConflict`）、Abort；执行环境为独立 worktree（会话态按分支名确定性解析，控制器重启可续）；API：`POST/GET /solo-dev/projects/{project}/binding` 与默认项目 `/solo-dev/binding`；引擎只依赖 Layer/FileWriter 接口，失败与冲突转 needs_human；测试：exec 包真实 git 生命周期/冲突/幂等、引擎级 fake 层六场景、server 层真实 mux + 鉴权 + git 端到端 | 已实现 |
| P2 | 容器化沙箱后端（docker/k8s/sandbox worker 挂载 worktree，`Job.Runtime` 生效）、Deliver 可选改为开 PR / 评审流、Repository CR 名称作为绑定来源、Dashboard 会话/变更视图 | 接口适配位已预留，待实现 |

### 12.5 Harness 执行器适配位（g-agentteams#446，按 harness-integration-guide 对齐）

出处：lazy-zyx 在 g-agentteams#446 的原话：「我们的一人团队里面是不是可以引入 harness 呢，做增强啊」。目标：把正式 Harness 运行时（codex / claudecode / qwenpaw / …）作为「分支 + 沙箱执行」的可插拔后端之一，增强/替代示例工程的确定性检查。**可行性结论：可行，且不需要改 Layer 接口**——`Job.Runtime`、`Session.Sandbox` 预留位正好承接；关键解耦点是两层正交：**git 层继续管分支、worktree 与交付合回（契约不变），Harness 层管「谁来开发验证」**。

**实现归属（对齐接入边界）**：Core 只维护适配接口、注册表、健康结果消费与恢复语义；适配器实现（SDK 调用、配置/消息转换、原生会话与回执注入）放对应独立 Harness 仓库，经 `exec.RegisterAdapter(name, factory)` 构建注入。Core 不嵌入任何 SDK，Core 自带适配器数量恒为零（测试钉住）。

接口抽象（`internal/solodev/exec/harness.go`，对齐 harness 准入边界）：

```go
type HarnessAdapter interface {
    RuntimeName() string
    // 运行时启动：对齐 AGENTTEAMS_CONTROLLER_URL / AUTH_TOKEN_FILE（凭据
    // 按引用）/ AGENTTEAMS_AGENT_ROLE / AGENTTEAMS_TEAM_NAME /
    // AGENTTEAMS_PROCESS_ID（每次启动新身份）。
    StartRuntime(ctx, StartSpec) (RuntimeHandle, error)
    // 健康检查：消费统一健康契约结果（ok | failed | unknown），
    // 原生探测与模型协议留在 Harness 仓库。
    Health(ctx, handle) HealthStatus
    // 需求执行：task/v1 begin/submit 语义或原生会话，落在会话 worktree，
    // 回执（processId + 原生 session/turn 证据）即闭环时间线证据。
    RunRequirement(ctx, handle, RequirementJob) (RunReceipt, error)
    // 恢复：process_id / generation 语义按 harness-recovery-boundaries ——
    // 重启用新 process id 重新登记、代次递增；副作用未知保留核验边界，
    // git 层状态（分支 + worktree）始终权威。
    Resume(ctx, handle, processID string, generation int64) error
}
```

引擎行为（已实现）：harness 会话（`session.sandbox` 前缀 `harness:`）在 `planned→working` 一步委派 `RequirementRunner`（Layer 可选能力，由 GitSandbox 在挂载适配器时实现），回执即验收证据并写入时间线（`harness-run`）；**确定性检查与自修在 harness 模式下整体跳过**——它们绝不能修改真实实现；后续 delivered→done 的合回（Deliver）不变。回执未通过、运行失败 → `needs_human`。

切换配置：

| 环境变量 | 值 | 行为 |
|---|---|---|
| `AGENTTEAMS_SOLODEV_EXEC_RUNTIME` | `builtin`（默认） | 内置确定性执行器，现状不变 |
| | `harness` | 开发委派给注册的 HarnessAdapter；未注册或未配置适配器名时降级 builtin 并记日志 |
| `AGENTTEAMS_SOLODEV_EXEC_ADAPTER` | 适配器名 | harness 模式必填（如 `codex`） |
| `AGENTTEAMS_SOLODEV_EXEC` | 不变 | `embedded` / `git-sandbox` / `off`（harness 仅在 `git-sandbox` 下生效） |

状态文档：需求级 `session` 新增可选 `processId` / `generation`（向后兼容）。测试：exec 层 fake 适配器全生命周期（启动变量对齐、委派、健康、恢复代次、交付合回不变、卸载回退、启动失败不静默）、Core 零适配器钉住；引擎级委派流程（单步到 verifying、时间线证据、确定性 marker 不落盘、交付合回）与失败/回执未通过转 needs_human。

## 13. 技能精炼实验（Harness² S2，g-agentteams#474 实现）

以真实需求池为任务流精炼项目技能（评估报告见 docs/design/harness2-evaluation.zh-CN.md §4 S2）。一个实验跑一次 Propose–Probe–Compose 对比：同一需求经真实闭环跑两遍——base 探针（不带编辑）与 edit 探针（候选技能编辑生效）——证据取闭环自身交付判定（状态 / 自修轮次 / 合并结果 / 回归检查），无需标准答案；采纳永远走人工审核（守护规则 2）。

### 13.1 数据与状态

- 状态文档新增 `refine` 数组（`RefineExperiment`：id / skillName / baseRequirementId / probeBaseId / probeEditId / status / edit / evidence / review），旧文档完全兼容（`ensure()` 初始化）。
- 需求新增可选 `refineId` / `refineRole`（`probe-base` | `probe-edit`）；探针是真实闭环需求（`source: refine`），复用基线需求的 FeatureKey，可在需求池直接查看。
- 实验状态机：`proposed → probing → awaiting_review → adopted | rejected`（探针执行异常 → `failed`）；每项目文档上限 50 个实验。
- 技能新增可选 `cue` 字段（Harness² 式适用线索），SKILL.md 渲染「适用线索（cue）」小节。

### 13.2 行为契约

1. **Start**：`POST /solo-dev/refine` `{requirementId, skillName?}`——基线必须是已有结果（done / needs_human）的非探针需求；探针需求不能作为新基线。配置了 `AGENTTEAMS_SOLODEV_REFINE_ADAPTER=<已注册提案器>` 时自动征求候选编辑；未配置（默认）等待人工提案。
2. **Propose**：`POST /solo-dev/refine/{id}/proposal` `{lesson, skillName?, cue?, description?, confidence?}`——lesson 必填（≤500 字），skillName 缺省取实验目标技能。提案器是可插拔接口 `solodev.RegisterRefineProposer`（Core 自带数量恒为零，实现放独立仓库）。
3. **Probe**：`POST /solo-dev/refine/{id}/probe`——创建探针对并经真实闭环 `Run` 执行；layer 模式下候选 SKILL.md 注入 edit 探针工作区 `skills/<name>/SKILL.md`（base 探针不注入），嵌入式模式如实记录「无执行工作区，候选仅随实验记录」。证据对比结论 improved / equal / worse + 诚实性注记（确定性执行器不消费技能内容，真实行为对比需 harness 模式 §12.5）。
4. **Review**：`POST /solo-dev/refine/{id}/review` `{approve, comment?}`——采纳时 lesson 带出处（实验 ID + 对比结论）追加进技能、cue/description 更新、版本 +1、SKILL.md 重渲染并写入技能层（与反馈回写同路径）；驳回则实验归档，技能不动。
5. 全部状态变更有审计事件（refine-start / refine-proposal / refine-probe / refine-evaluate / refine-review）与基线需求时间线记录。

### 13.3 API

| 路由（默认项目） | 说明 | 权限 |
|---|---|---|
| `POST /api/v1/enterprise/solo-dev/refine` | 创建实验 | 管理员 |
| `GET /api/v1/enterprise/solo-dev/refine` | 实验列表（新→旧） | 登录 |
| `GET /api/v1/enterprise/solo-dev/refine/{id}` | 实验详情（含 evidence） | 登录 |
| `POST …/refine/{id}/proposal` | 提交候选编辑 | 管理员 |
| `POST …/refine/{id}/probe` | 执行探针对并记录证据 | 管理员 |
| `POST …/refine/{id}/review` | 人工审核（采纳/驳回） | 管理员 |

按项目寻址与第 11 节一致：`/projects/{project}/refine…` 或 `?project=<name>`；实验按项目状态文档隔离。

### 13.4 测试覆盖

- 引擎级（internal/solodev/refine_test.go）：嵌入式全生命周期采纳（lesson 出处 / cue / 版本 / SKILL.md 重渲染）、驳回不动技能、采纳补建缺失技能、校验（404 / 409 / 400）、对比结论表驱动、提案器注册表 + 自动提案 + 失败响亮可兜底、layer 模式候选注入 edit 探针工作区而 base 不注入。
- 路由级（internal/server/solodev_refine_routes_test.go）：真实 mux + 鉴权链端到端（默认项目全流程、权限门、404 契约、项目隔离）。

## 14. P2b 预备：适配器注入契约与准入验收（g-agentteams#490 选型 b）

第一个真适配器（建议 codex，worker 角色）实现在对应独立 Harness 仓库；本节把 Core 侧能预备的全部就绪：注入接缝、可复用准入测试套件、适配器骨架与验收清单。仓库/环境就绪后直接填实现、跑验收即可。

### 14.1 构建注入接缝（`internal/harnessadapters`）

Core 构建不含任何适配器（exec 测试钉住零注册）。注入步骤：

1. Harness 仓库以 git 子模块钉到已测发布版（如 `agentteams-harness-codex/`），其 Go 包在 `init()` 里 `exec.RegisterAdapter("codex", factory)`；
2. `internal/harnessadapters/adapters.go` 增加一行 blank import（该文件只有包注释与说明，注入即改此文件）；
3. 运行时以 `AGENTTEAMS_SOLODEV_EXEC_RUNTIME=harness` + `AGENTTEAMS_SOLODEV_EXEC_ADAPTER=codex` 选择；未注册名自动降级 builtin 并记日志（已有行为）。

约束：适配器包不得把模型 SDK 引入 Core 的依赖图之外的部分（其 SDK 依赖留在自己 module）；凭据只按引用（`AGENTTEAMS_AUTH_TOKEN_FILE`）。

### 14.2 适配器骨架（codex，worker 角色）

Harness 仓库侧的骨架（拷入后填 TODO）：

```go
package solodev

import (
    "context"
    "fmt"
    "os"
    "os/exec"

    "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/solodev/exec"
)

// Adapter runs the codex harness entrypoint with the formal launch
// variables; the session worktree is the workspace.
type Adapter struct{ bin string } // codex harness CLI / image entrypoint

func New() exec.HarnessAdapter { return &Adapter{bin: os.Getenv("AGENTTEAMS_CODEX_BIN")} }

func (a *Adapter) RuntimeName() string { return "codex" }

func (a *Adapter) StartRuntime(ctx context.Context, spec exec.StartSpec) (exec.RuntimeHandle, error) {
    if spec.Role != "worker" {
        return exec.RuntimeHandle{}, fmt.Errorf("codex adapter: role %q not admitted; worker only", spec.Role)
    }
    // TODO: launch the harness entrypoint (process or container) with:
    //   AGENTTEAMS_CONTROLLER_URL=spec.ControllerURL
    //   AGENTTEAMS_AUTH_TOKEN_FILE=spec.TokenFile   (credential by reference)
    //   AGENTTEAMS_AGENT_ROLE=worker  AGENTTEAMS_TEAM_NAME=spec.Team
    //   AGENTTEAMS_PROCESS_ID=spec.ProcessID          (new identity per launch)
    // working dir = spec.Workspace (the session worktree)
    // return the real handle (runtime + processId), error on any failure.
    return exec.RuntimeHandle{}, errors.New("TODO: implement launch")
}

func (a *Adapter) Health(ctx context.Context, h exec.RuntimeHandle) exec.HealthStatus {
    // TODO: consume the unified health contract (harness-health.md) from
    // the launched runtime; map to ok|failed|unknown only. Unknown handle
    // => unknown, never an empty status or a panic.
    return exec.HealthStatus{Status: "unknown", Reason: "TODO"}
}

func (a *Adapter) RunRequirement(ctx context.Context, h exec.RuntimeHandle, job exec.RequirementJob) (exec.RunReceipt, error) {
    // TODO: run the requirement in the worktree via task/v1 begin/submit or
    // a native codex session; the receipt (processId + native session/turn
    // evidence) is the loop's acceptance evidence. An OK receipt MUST carry
    // identity or session evidence — never a bare OK.
    return exec.RunReceipt{}, errors.New("TODO: implement run")
}

func (a *Adapter) Resume(ctx context.Context, h exec.RuntimeHandle, processID string, generation int64) error {
    // TODO: harness-recovery-boundaries — re-register under the new process
    // id; unknown side effects keep the verification boundary; git layer
    // state stays authoritative.
    return errors.New("TODO: implement resume")
}

func init() { exec.RegisterAdapter("codex", New) }
```

### 14.3 验收清单（指南 §7 → 适配器范围映射）

验收分两层。**第一层（可自动化，本轮已就绪）**：`internal/solodev/exec/admittance` 测试套件，Harness 仓库在自己的测试里调用：

- `admittance.CheckContract(t, "codex", adapter)`：运行时名非空；健康契约闭集（ok/failed/unknown），未知 handle 不 panic、不空状态；
- `admittance.Lifecycle(t, "codex", adapter, live)`：启动变量齐全、handle 带新 processId、健康闭集、OK 回执必须带身份/会话证据（裸 OK 判失败）、Resume 新身份成功、再次启动产生新 processId；
- `admittance.StartFailure(t, adapter, failingStart)`：启动失败必须返回 error（响亮，不静默成功）。

**第二层（需真实环境，按指南 §7 记录）**：

| 验收项 | 范围（worker/worktree） | 证据 |
| --- | --- | --- |
| 启动与契约 | 正式入口、真实 SDK 调用、真实 Trace、技能加载 | 实际模型请求记录 + 公共 Task 记录 |
| 简单/复杂任务 | 各 10 组干净协议成功（300s/900s 目标） | tests/task-protocol 运行汇总 |
| 同 Harness 重启 | 检查点在、有剩余步骤时重启续跑 | 原 Worker/Task ID 保持、步骤仅执行一次 |
| 并发与异常 | 重复投递、提交响应未知、取消 | 来源匹配、幂等、未知副作用待核验 |
| 会话独立调度 | worktree 内并行会话互不串用 | 两侧各自交付 |
| 引擎闭环 | S2 精炼实验 edit 探针产生**真实行为对比** | 对比结论 ≠ equal 的证据 + 技能采纳记录 |

准入结论需同时给出两层结果：第一层全绿 + 第二层按指南 §7 记录（20 组协议、重启与异常门禁）。第二层无法在 Core CI 自动化的部分保留原始尝试记录，报告单列。

### 14.4 就绪状态

- [x] `internal/solodev/exec/admittance`：准入测试套件（含自测：契约正确 adapter 通过、裸 OK 回执/复用身份/空健康状态/Resume 失败/静默启动失败均被捕获）
- [x] `internal/harnessadapters`：注入接缝（默认零 import，Core 零适配器不变）
- [x] 适配器骨架（§14.2）与验收清单（§14.3）
- [ ] codex 适配器实现（Harness 仓库）
- [ ] §7 真实环境验收（需 codex CLI/镜像与模型凭据）

## 15. 运行配置后台可维护（g-agentteams#578）

此前执行层与精炼提案器只能靠环境变量（`AGENTTEAMS_SOLODEV_EXEC`、`AGENTTEAMS_SOLODEV_EXEC_ROOT`、`AGENTTEAMS_SOLODEV_EXEC_RUNTIME`、`AGENTTEAMS_SOLODEV_EXEC_ADAPTER`、`AGENTTEAMS_SOLODEV_REFINE_ADAPTER`）配置，改一次要重建容器。本节把这组配置搬到后台（Dashboard 可维护），语义：

- **优先级**：后台已保存的配置 > 环境变量 > 内置默认值；字段留空即清除覆盖、回落到环境变量。什么都不存 = 与历史行为逐字节一致（零变化）。
- **持久化**：部署级全局文档 `enterprise/solo-dev-config.json`（条件写 + 有界重试，冲突 409；无对象存储时退化为内存存储，重启即失）。该键在 `enterprise/solo-dev/` 项目根之外，不会出现在项目列表里。
- **热生效**：PUT 保存后立即重建执行层与提案器并替换运行中的服务（无需重启 Controller）。切换对后续请求生效；切换时刻已在进行中的操作沿用其捕获的层对象，层失败/层被移除一律走既有 `needs_human` 路径（守护规则 3，绝不静默成功）。项目绑定无需重做：引擎的 `ensureBound` 会从状态文档持久化的 `ExecutionConfig` 自动重建层内绑定（与控制器重启后的恢复同一语义）。
- **响亮降级**：不可行的组合（git-sandbox 缺根目录、harness 无适配器/适配器未注册/harness 用于非 git 层、提案器未注册）在启动日志与 API 响应的 `warnings` 中明示，并回落到安全默认（embedded / builtin / 人工提案）。完全非法的枚举值在 PUT 时直接 400。

### 15.1 API 契约（企业鉴权链，读写均限管理员——含部署形态信息）

`GET /api/v1/enterprise/solo-dev/config`（未登录 401，非管理员 403）：

```json
{
  "config": {                        // 后台已保存的配置；未保存过则字段全空
    "execLayer": "git-sandbox",      // embedded | git-sandbox | off（空=跟随环境）
    "execRoot":  "C:/solodev-rt",    // git-sandbox 镜像/worktree 根目录
    "execRuntime": "builtin",        // builtin | harness
    "execAdapter": "",               // harness 适配器名
    "refineAdapter": "",             // 精炼提案器名
    "updatedAt": "2027-01-02T01:23:45Z",
    "updatedBy": "admin"
  },
  "effective": {                     // 实际生效值（解析后）
    "execLayer": "git-sandbox", "execRuntime": "builtin",
    "sources": {                     // 每个字段的来源：stored | env | default
      "execLayer": "stored", "execRoot": "stored", "execRuntime": "default",
      "execAdapter": "default", "refineAdapter": "default"
    },
    "warnings": []
  },
  "registered": {                    // 供前端下拉框
    "execAdapters": [],              // exec.RegisterAdapter 已注册的适配器
    "refineProposers": []            // RegisterRefineProposer 已注册的提案器
  },
  "envNames": {                      // 各字段回落的环境变量名
    "execLayer": "AGENTTEAMS_SOLODEV_EXEC",
    "execRoot": "AGENTTEAMS_SOLODEV_EXEC_ROOT",
    "execRuntime": "AGENTTEAMS_SOLODEV_EXEC_RUNTIME",
    "execAdapter": "AGENTTEAMS_SOLODEV_EXEC_ADAPTER",
    "refineAdapter": "AGENTTEAMS_SOLODEV_REFINE_ADAPTER"
  }
}
```

`PUT /api/v1/enterprise/solo-dev/config`：请求体只含五个配置字段（`DisallowUnknownFields`，未知字段 400）；`updatedAt/updatedBy` 由服务端盖章。校验规则：`execLayer ∈ embedded|git-sandbox|off`、`execRuntime ∈ builtin|harness`、git-sandbox 必须给出 `execRoot`（或环境已提供）。成功返回与 GET 相同结构的视图（含降级 warnings）。并发保存 409；审计动作 `solo_dev_config_update`。

### 15.2 前端对接要点

- 一人团队页（或后台设置页）新增「运行配置」面板：先 GET 渲染，`effective.sources` 标注每个字段是「后台已配置 / 环境变量 / 默认」，`registered` 提供适配器/提案器下拉，`effective.warnings` 以醒目条展示。
- PUT 成功后用响应直接刷新面板；409 提示「刷新后重试」。
- `execRuntime=harness` 需先有已注册适配器（`registered.execAdapters` 非空）；否则提交会成功但 effective 回落 builtin 并给出 warning——UI 应在提交前提示。

### 15.3 测试覆盖

- 单测（`internal/solodev/config_test.go`）：优先级链、响亮降级矩阵（层不匹配/缺适配器名/未注册/缺根目录）、BuildLayer 选型、ApplyRuntime 热切换（层与提案器替换、off 双摘除）、输入校验、配置存储回路（内存 + OSS 条件写、键不在项目根）。
- 路由级（`internal/server/solodev_config_routes_test.go`）：真实 mux + 鉴权链端到端——管理员门、默认视图、400 校验矩阵、保存后 `sources=stored`、热生效（binding 端点从「执行层未启用」变为进入真实绑定流程）。
