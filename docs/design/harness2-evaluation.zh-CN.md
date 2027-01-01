# Harness² 评估：用于一人团队的 Skill 优化与流程优化

状态：评估报告（spike 已实际跑通）。日期：2027-01-01。
对象：[google-research/harness2](https://github.com/google-research/harness2)（论文 arXiv:2610.14224《Recursive Agent Harnessing for an Open World》，Apache 2.0，研究项目，非 Google 官方支持产品）。

## 1. 结论

- Harness² 的核心能力与一人团队（solo-dev）的「技能蒸馏 + 学习反馈」同源：它用**执行证据**（无需标准答案）递归优化围绕模型的 harness——八个可编辑组件：system prompt、guardrails、memory、tool guidance、subagents、skills、scripts、plugins。
- 架构上与我们的执行层天然对齐（见 §3 映射表）：我们的 P2a `HarnessAdapter` ≈ 它的 `Substrate` 接缝；我们的 solo-dev 闭环 ≈ 它的 `BenchmarkAdapter` 接缝；我们的技能蒸馏 ≈ 它的经验库（Library）。
- 建议**吸收思想为主、直接复用代码为辅**：短期把它的经验条目结构（cue/lesson/evidence/confidence）与「行为对比取证」方法论吸收进 solo-dev 技能蒸馏；中期做一个基于真实需求流的离线 harness 精炼任务；直接集成 harness2 本体作为 P3 可选（需容器沙箱 + 网络隔离）。
- 已在 Windows 本地实际跑通其确定性 demo（完整 Propose–Probe–Compose + 经验库沉淀），过程中发现并修复两个上游 Windows 兼容缺陷（§5，可上游 PR）。

## 2. Harness² 是什么（实测摘要）

harness 定义为「让模型成为 agent 的外围系统」；harnessing 即优化该系统的过程。两层递归，模型权重不动：

1. **任务级递归（Propose–Probe–Compose）**：harness 编辑器对同一任务提出若干候选编辑（invariant + domain 两类）；每个候选在同一任务上试探执行（probe）；按行为差异（contrast）合成精炼后的 harness。不需要标准答案——判定依据是「候选行为之间可观察的对比」。
2. **改进级递归（Library）**：每个任务采纳的 harness **整棵组件树**连同结构化经验条目（cue / lesson / evidence / confidence）按领域沉淀到 `<root>/<mode>/<domain>/harnesses/<task>/`，并从磁盘重建 `INDEX.md`；下一个任务按领域检索，携带完整树而非摘要。

每任务预算固定为 R=4k 次执行（k 个 base + 2k 候选 probe + k 个 final）与 P=3k 个改进会话（Ledger 严格校验恒等式，防重复 label 静默覆盖）。

本地 demo 实测产物（`runs/demo`）：

- base harness 的 `scripts/summarize.py` 带 `if amount > 0` 过滤，漏记贷方；
- 候选编辑「去掉正数过滤」经 probe 执行后与 base 产生行为对比（Total 105.25 vs 85.15），合成采纳；
- 采纳结果整树入库，`EXPERIENCE.md` 记录 cue（何时适用）、lesson（改什么）、evidence（哪次执行对比支持）、confidence；
- 第二个同领域任务启动时 `library_entries_before=1`，直接从经验库起步。

## 3. 架构映射（Harness² 接缝 → AgentTeams 对应物）

| Harness² 接缝 | 职责 | AgentTeams 对应物 | 差距 |
|---|---|---|---|
| `SurfaceSpec`（c1..c8 可编辑树：skills/SKILL.md、sub_agents、scripts、plugins、hooks、always-on 文件 + 大小写规则 + 校验器） | 定义「哪些外围组件可被自动改进」 | worker 的 `SKILL.md` 技能、`AGENTS.md`/角色提示、`worker-skills` 下发、shared/lib 脚本 | 形态几乎同构（`skills/<name>/SKILL.md` 完全一致）；需要为我们的运行时定义一份 SurfaceSpec |
| `Substrate`（materialise 按 install_mode 装配树；execute 跑 rollout；read_trajectory 归一到 [ACTION]/[OBSERVATION] 语法；preflight） | 执行器生态位 | T-31 执行层 `exec.HarnessAdapter`（P2a 已落地：启动变量/健康/回执/恢复） | 已有对应插槽；需要写一个把 `HarnessAdapter` 包成 `Substrate` 的适配层 |
| `BenchmarkAdapter`（tasks / task_prompt / execute(harness_dir) / delivered / trajectory / score / base_harness） | 提供「真实工作 + 交付判定」的接缝，方法逻辑零侵入 | solo-dev 闭环：需求池=tasks、需求文本=task_prompt、`exec.Layer` 沙箱执行=execute、确定性检查/合并成功=delivered、`Observe`=trajectory | 闭环已具备全部素材；缺一个把这些暴露为 BenchmarkAdapter 语义的适配器 |
| Library（整树 + EXPERIENCE.md cue/lesson/evidence/confidence，按领域检索） | 跨任务经验沉淀 | 技能蒸馏：`teams/<team>/skills/<name>/SKILL.md` + 复用/学习反馈（学习记录） | 我们蒸馏出的是「结论」，缺 evidence/confidence 结构与「整树回放」能力 |
| Ledger（R=4k/P=3k 恒等式校验、重复 label 检测） | 成本与正确性审计 | 用量底座（token 预算、审计事件） | 概念一致，可直接借鉴校验思路 |
| 防泄漏（`assert_tree_has_no_grader_verdicts`、leak_globs、BenchPrompts 禁词校验） | 防止评测信号泄入 harness | guardrail 2（保留人工决策）、harness 会话跳过确定性检查原则 | 理念相同；Harness² 的「禁词即在提示里出现评分词即拒绝」值得吸收 |

关键观察：Harness² 的三个接缝都是 Protocol，方法逻辑与基准/执行器完全解耦——与我们「Core 不嵌 SDK、适配器从外部仓库注入」的既定边界一致。

## 4. 落地路径建议（按投入递增）

### S1 吸收经验条目结构（已实现，随 §13 一起落地）

**实现状态：已落地**（设计契约见 solo-dev-team.zh-CN.md §13.1/§13.2，g-agentteams#474/#481）：

- `cue`：蒸馏时从需求分类派生适用线索（「当需求涉及「标签」时」），存量技能下次蒸馏自动补齐（不覆盖手工设置），SKILL.md 渲染「适用线索（cue）」小节；
- `lesson` + `evidence`：常规蒸馏现在把本需求的自修记录与用户反馈都以带出处形式写进技能——`<lesson>（证据：需求 <reqId> 自修记录 / 用户反馈 <n>/5）`；技能精炼实验采纳的 lesson 带 `（证据：精炼实验 <expId>，对比结论 <verdict>）`；
- `confidence`：由证据类型承载（自修记录 / 用户反馈评分 / 单需求对比），不单独造假指标。

收益：SKILL.md 里每条经验都可追溯到具体需求执行，可检索、可回放、可审。

### S2 基于真实需求流的离线 harness 精炼任务（已实现，g-agentteams#474）

**实现状态：已落地并推送**（设计契约见 solo-dev-team.zh-CN.md §13）。以某项目需求池为任务流，按 Propose–Probe–Compose 精炼项目技能：

1. 取一条已有结果的需求作为基线任务；
2. 探针对：同一需求经真实闭环跑两遍——base 探针（不带编辑）与 edit 探针（候选技能编辑生效，layer 模式下注入工作区 `skills/<name>/SKILL.md`）——同一条件下的 A/B 对比，而非拿历史首跑摩擦当基线；
3. 判定证据来自**闭环自带的交付判定**（状态 / 自修轮次 / 合并结果 / 回归检查），无需标准答案；证据附诚实性注记：确定性执行器不消费技能内容，真实行为对比需 harness 模式（§12.5）；
4. 采纳经 **人工审核**（guardrail 2）：lesson 带出处（实验 ID + 对比结论）追加进技能、cue/description 更新、SKILL.md 重渲染；
5. 提案器可插拔（`RegisterRefineProposer`，Core 自带数量恒为零），未配置时走人工提案 API 兜底；全部转 needs_human/审计 loud 记录。

每实验 = 2 次闭环执行（embedded 免模型费用；harness 模式即 R≈2×k）。

### S3 直接集成 harness2 本体（大，可选，P3）

前置条件全部在我们已有路线内：

- 容器沙箱（P2c）：harness2 的执行器默认网络 unrestricted、Codex 关沙箱（README 明确警告），必须先用容器 + 网络限制包住；
- `Substrate` 适配器：把我们的 HarnessAdapter/P2c 沙箱暴露为其 Substrate（install_mode 用 `workspace_config` 类似物，把 skills 目录装配进 worktree）；
- `BenchmarkAdapter` 适配器：solo-dev 闭环语义（§3 第三行）；
- 领域划分：直接用「项目」（`domain_of` = project name），经验库天然按项目隔离，与多项目状态布局一致。

许可证 Apache 2.0 允许商用集成；但它是研究代码（我们实测发现两个平台 bug，§5），且每任务 4k 次执行的模型成本需要明确的预算开关。**默认建议不集成本体**，S1+S2 已覆盖 skill 优化的主要价值；S3 留作算法对照实验。

## 5. 实测记录（Windows 本地，2027-01-01）

环境：Windows 11 + Python 3.12 + uv。上游 README 仅声明支持 Linux；实测发现两个 Windows 缺陷并在本地 spike 克隆修复：

1. `harness2/core/schedule.py::_write_summary` 直接 `import fcntl`（Unix-only）→ Windows 上以 try/except 降级为无锁（demo 单进程安全）；
2. `harness2/core/tree.py::read_tree` 以平台原生分隔符作树键（`scripts\summarize.py`），而 `is_allowed`/`_check_script_refs` 等全部按 `scripts/summarize.py` 匹配 → 编辑过的脚本被判「不在 harness 内」，所有候选静默回退 base，选择阶段 StopIteration。修复：`rel = normalize_rel(str(p.relative_to(d)))`。第二个缺陷的影响是**编辑被静默丢弃、结果看似合理实则全错**，值得上游 PR。

修复后 `harness2-demo --output runs/demo --k 2` 全绿（2 任务完成、28 次执行、32 次编辑调用，含 parallel/sequential 两模式）。本地 spike 位于 `E:\code\harness2-spike`（独立克隆，未混入本仓库）。

## 6. 流程优化（process）角度的补充

「流程优化」落在 c1..c8 的另四个组件上，同样可借鉴：

- **subagents**（`sub_agents/<name>/AGENT.md`）：对应我们的 Worker 分工模板——可按行为对比自动精炼子任务委派提示；
- **scripts / plugins / hooks**：对应我们 shared/lib 与 worker 的 middleware——把「每轮固定做的人工步骤」固化成脚本/钩子，由递归评估是否减少了错误；
- **改进级递归的「整树回放」**：与我们技能蒸馏最大的差异——它沉淀的是可执行的完整组件树（不止结论），S1/S2 若吸收这一点，技能就是「SKILL.md + 配套脚本」一起蒸馏，而非仅 markdown。
