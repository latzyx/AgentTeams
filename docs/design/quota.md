# 统一额度与用量（Quota & Usage）

- 状态：P0-1 额度底座 + P0-4 并发与 Token 成本治理（`AGENTTEAMS_QUOTA_ENABLED` 默认关闭）
- 代码：`agentteams-controller/internal/quota/`、`agentteams-controller/internal/server/quota_handler.go`
- 存储：对象存储 `quota/` 前缀（见 [state-and-storage-layers.md](state-and-storage-layers.md)）
- 配置：Helm `controller.quota.*` / 环境变量 `AGENTTEAMS_QUOTA_*`

## 1. 目标与边界

- 为**组织 / 团队 / 用户 / Agent / Endpoint / IM 渠道**提供统一的额度策略、持久计量、执行点校验、降级与查询能力。
- **默认只告警**（`overage: warn`）：管理员显式把某条规则设为 `throttle` / `pause` / `block` 才会阻断新工作；已在进行中的工作与已验收结果不受影响。
- 关闭总开关（`AGENTTEAMS_QUOTA_ENABLED=0`，默认）时，不注册 `/api/v1/quotas*`、`/api/v1/usage` 路由，所有执行点直通，既有单测/E2E/企业版行为不变。
- 不做计费/出账/支付；货币化留到后续阶段。

## 2. 主体与继承

主体层次：`Org`（部署级组织，默认名 `default`，可用 `AGENTTEAMS_QUOTA_ORG` 覆盖）→ `Team` → 具体主体（`Human` / `Worker` / `Endpoint` / `IMChannel`）。

- 计算链：`[主体, Team(若提供), Org]`（Team 主体为 `[Team, Org]`，Org 主体为 `[Org]`）。
- 每个层级可有一条策略；用量写入时沿链把同一份用量计入每一级的台账，因此每一级的规则都约束**该级及其下级**的总用量。
- **最严者生效**：同时检查链上所有匹配规则；`throttle` / `pause` / `block` 任一超限即拒绝/暂停；`warn` 超限只告警放行。状态接口选择最紧张（利用率最高，同级按阻断强度）的规则作为 `binding`（返回 `level` 字段）。

## 3. 资源维度

| 维度 ID | 类型 | 说明 | 已接入执行点 |
|---|---|---|---|
| `concurrency.activeMainTasks` | 计数型（预留） | 进行中主任务数 | `POST /api/v1/tasks` 新主任务派发（超限 429；完成/取消释放；TTL 兜底） |
| `concurrency.endpointRequests` | 计数型（预留） | Endpoint 在途请求 | 企业版 `chat/completions`（与现有 `maxConcurrent` 叠加，取更严者） |
| `usage.tokens` | 累计型（minute/hour/day/month/total） | 模型 Token 用量 | `task persist` 的 Langfuse 计量增量入账；主体 token 额度暂停 → `quota_paused`；网关/Langfuse 对账接口 `POST /api/v1/quotas/metering/gateway` |
| `usage.imMessages` | 累计型 | IM 入站/出站消息条数 | `internal/im` 回调入站、显式发送、Matrix 中继；超限丢弃/429 |
| `usage.endpointInvocations` | 累计型 | Endpoint 调用次数 | 企业版 `chat/completions` 成功调用计量 |
| `resources.agents` | 计数型（预留） | Agent（Worker）数量 | `POST /api/v1/workers` 创建（超限 429/409；删除 Worker 释放） |
| `storage.taskArtifactsBytes` | 累计型 | 任务产物字节数 | `POST /api/v1/tasks/{id}/files` 新产物写入前校验与提交计量 |
| `storage.bytes` / `storage.humanWorkspaceBytes` / `storage.teamSharedBytes` | 累计型 | 存储字节（预留维度） | 人类文件区沿用现有 `413 quota_exceeded` 台账；本模块可经 metering 接口补账 |
| `usage.llmRequests` / `usage.toolCalls` / `rate.apiRequests` / `concurrency.activeWorkers` / `concurrency.llmInFlight` / `resources.teams` / `resources.seats` | — | 策略可声明、用量可查询/对账，P0 暂未挂执行点 | 后续阶段接入 |

维度集合是封闭的：策略中出现未知维度返回 400。计数型（`concurrency.*`、`resources.*`）只统计未释放的预留；累计型按窗口累计 `used`（支持负增量释放，台账不低于 0）。

### 窗口

`minute | hour | day | month | total`。自然窗口按 UTC 计算并给出 `resetAt`；`total` 不重置（返回空 `resetAt`）。累计型同时维护五个窗口桶，策略后可看到历史用量。`burst` 字段被校验并存储，P0 未执行。

### 超限动作

| 动作 | 行为 | HTTP 映射 |
|---|---|---|
| `warn`（默认） | 放行；写审计 `quota_degrade` | 200/201 正常返回 |
| `throttle` | 拒绝新请求 | `429` + `Retry-After` |
| `pause` | 拒绝新派发；`task persist` 命中 token 额度时任务 `paused`（`state=quota_paused`） | `429`（任务派发）/任务状态 `paused` |
| `block` | 拒绝新创建/新写入 | `409` |
| `degrade` | 预留动作，P0 等同 `warn` 记录 | — |

`softPct`：达到百分比即进入 `soft` 状态（状态接口 `degraded` 列表 + 审计 `quota_degrade`），但仍放行。硬限只由 `throttle` / `pause` / `block` 触发。

## 4. 存储模型

P0 采用**对象存储文档 + 条件写（ETag CAS）**，与现有企业版/人类文件台账一致，多副本共享同一份状态；尚未新增 `QuotaPolicy` CRD（原因：不引入 CRD 生成/Helm CRD 升级链的阻塞，且本地 embedded 模式无 CRD 声明面）。

- 策略：`quota/policies/<Kind>/<name>.json`，带 `revision` 乐观锁；`PUT` 必须提交当前 `revision`（新建为 0），冲突返回 409。
- 台账：`quota/ledgers/<Kind>/<name>.json`，`{revision, buckets: {"<dim>@<window>@<period>": {used, reservations:{token:{quantity,expiresAt}}}}}`
  - 每级台账独立条件写（`If-Match`；首次 `If-None-Match:*`），CAS 冲突重读重试（最多 64 次），重试耗尽或后端不支持条件写返回 **503 fail-closed**。
  - 跨层级预留按「主体 → Team → Org」顺序 CAS 写入，任一层硬限拒绝或失败时回滚已预留层级。
  - 注意：`quota/` 前缀会被 `ListObjects` 列出，`GET /api/v1/usage` 逐事件读取 `quota/events/<YYYY-MM-DD>/<eventId>.json`。
- 事件：`quota/events/<YYYY-MM-DD>/<eventId>.json`，逐事件对象 + `If-None-Match` 创建，天然幂等（`eventId` 重复返回 `duplicates`，不会重复入账）。
- 引用：`quota/lease-refs/<sha256(ref)>.json`，供任务/Worker 生命周期按 id 释放预留。
- **向 CRD 迁移**：后续可将策略文档迁为 `QuotaPolicy`（`agentteams.io/v1beta1`）由 controller-runtime 管理，API 契约（第 5 节）与存储键不变；台账/事件仍留在对象存储（高写入频率不适合 etcd）。

## 5. API 契约（供前端额度中心）

所有路由受现有认证/鉴权保护：写策略、对账、网关计量仅 `admin`/`manager`；读取对 L2 Human / Team Leader 仅开放自己的团队/本人（越权返回 404 防探测）。

### `GET /api/v1/quotas/{subjectKind}/{name}`

返回策略；未配置时返回空 `limits` 与 `revision: 0`。

```json
{
  "subject": {"kind": "Team", "name": "alpha"},
  "revision": 3,
  "updatedAt": "2026-12-31T12:00:00Z",
  "updatedBy": "admin",
  "limits": [
    {"dimension": "usage.tokens", "limit": 1000000, "window": "month", "softPct": 80, "overage": "warn"},
    {"dimension": "concurrency.activeMainTasks", "limit": 2, "window": "total", "overage": "throttle"}
  ]
}
```

### `PUT /api/v1/quotas/{subjectKind}/{name}`

请求 `{"revision": <int>, "limits": [...]}`；`revision` 必填（新建 0）。成功 200 返回新策略（`revision` 自增 1）；校验失败 400；版本冲突 409 `revision_conflict`；存储不可用 503。

### `GET /api/v1/quotas/status?subject=Kind/name[&team=team]`

```json
{
  "subject": {"kind": "Team", "name": "alpha"},
  "generatedAt": "2026-12-31T12:00:00Z",
  "dimensions": {
    "usage.tokens": {
      "used": 850, "limit": 1000, "remaining": 150,
      "window": "month", "resetAt": "2027-01-01T00:00:00Z",
      "softPct": 80, "overage": "warn", "state": "soft", "level": "Team/alpha"
    }
  },
  "degraded": [
    {"dimension": "usage.tokens", "level": "Team/alpha", "state": "soft", "overage": "warn", "used": 850, "limit": 1000}
  ]
}
```

`state`：`ok | soft | exceeded`。`level` 为生效规则所在层级。

### `GET /api/v1/usage`

参数：`subject=Kind/name`、`team`、`dimension`、`from`/`to`（RFC3339，默认最近 7 天，最大 366 天）、`window=hour|day|month`、`groupBy=subject|dimension|source|team|day|hour|month`、`cursor`（不透明分页游标）、`limit`（1..200，默认 50）。
返回 `events`（逐条）或 `groups`（聚合 `{key, quantity, count}`），以及过滤后 `totals`、`cursor`、`from`、`to`。非管理员必须指定有权限的 `subject`。

### `POST /api/v1/quotas/reconcile`

管理员触发对账：清理超过 TTL 的泄漏预留（例如崩溃的派发/漏释放的任务），返回 `{ok, ledgersScanned, purgedReservations, at}`，写审计 `usage_reconcile`。

### `POST /api/v1/quotas/metering/gateway`

模型网关 / Langfuse / Harness 上报计量（幂等，按 `id` 去重；仅允许累计型维度，`quantity` 可正可负）：

```json
{"events": [{"id": "gw-20261231-0001", "ts": "2026-12-31T12:00:00Z",
  "subjectKind": "Team", "subjectName": "alpha", "team": "alpha",
  "dimension": "usage.tokens", "quantity": 1234, "source": "gateway", "ref": "req-abc"}]}
```

返回 `{accepted, duplicates, rejected: [{index, error}]}`。对账口径：P0 以 Langfuse（`task persist` 增量）+ 控制面计数为主，网关对账接口预留；P1 由网关按 consumer 推送/拉取作为硬限权威。

### 统一错误体

```json
{
  "error": "quota_exceeded",
  "code": "quota_exceeded",
  "message": "quota exceeded for Team/alpha usage.tokens: used 100/100 (month window) tokens",
  "dimension": "usage.tokens",
  "limit": 100,
  "used": 100,
  "window": "month",
  "resetAt": "2027-01-01T00:00:00Z",
  "action": "upgrade",
  "overage": "throttle",
  "level": "Team/alpha",
  "subject": "Team/alpha"
}
```

- `action`：`upgrade`（resources/usage）、`cleanup`（storage）、`contact_admin`（其他）。
- 硬限 `throttle`/`pause` → 429（带 `Retry-After`）；`block` → 409。存储/条件写失败 → 503 `{error:"quota_unavailable", code:"quota_unavailable", message:"quota storage unavailable; request rejected (fail closed)"}`。
- 企业版 Endpoint 路由返回同样的 `quota_exceeded` 字段。

### 任务视图

`GET /api/v1/tasks/{id}` 在额度开启时增加 `quota` 块：`{team, tokens: <DimensionStatus>, degraded: [...], paused: "quota_paused"|"budget_reached"|"expired"}`（暂停状态来自任务 `persist.state`）。

## 6. 执行点

| 执行点 | 代码位置 | 行为 |
|---|---|---|
| 主任务派发 | `internal/server/task_create.go` (`CreateTask`) | 新任务（非重复请求）以 `Team/<team>` 主体申请 `concurrency.activeMainTasks=1`（KeepRef `task:<id>`）；硬限拒 429，未注册任务；完成/取消通过 `ReleaseRef` 释放；泄漏由 reconcile 清理 |
| 任务 Token 预算暂停 | `internal/server/task_persist_limits.go`、`task_persist_pause.go`、`task_persist.go` | `task persist` 已有 `maxTokens`/`deadline` 语义不变（`budget_reached`/`expired`）；新增 `quota_paused`（团队 `usage.tokens` 硬限达到）与 `state=quota_paused` 暂停，通知复用 persist Matrix 提示；恢复沿用提高额度 + `POST /api/v1/tasks/{id}/persist` 重新启用；`POST /persist` 新增可选 `inheritQuota: true`，未显式给 `maxTokens` 时继承团队 `usage.tokens` 剩余额度（无策略返回 409）；Langfuse 计量增量入账为 `usage.tokens` 事件（事件 id `persist:<taskId>:<total>` 幂等） |
| Agent 数量 | `internal/server/resource_handler.go` (`CreateWorker`/`DeleteWorker`) | Org 层 `resources.agents` 预留 `worker:<name>`；硬限拒 429/409；创建失败回滚；删除释放 |
| Endpoint 并发/调用 | `internal/enterprise/endpoints.go` | 与 `maxConcurrent` 并存：`concurrency.endpointRequests` 预留 + 成功调用计入 `usage.endpointInvocations` |
| IM 渠道消息 | `internal/im/service.go` | 入站回调、显式发送、Matrix 中继按 `IMChannel/<channelID>` 申请并提交 `usage.imMessages=1`；超限入站丢弃记日志、出站 429 |
| 任务产物存储 | `internal/server/task_file_publish.go` | 新产物写入前 `storage.taskArtifactsBytes` 预留（字节数），提交后计入 `used`；失败释放 |
| 人类文件配额 | 既有 `internal/server/human_quota_ledger.go` | 保持原 `413 quota_exceeded` 语义，不变 |

## 7. 审计

- 新增 action：`quota_policy_update`、`quota_exceeded`、`quota_degrade`、`usage_reconcile`（`GET /api/v1/audit` 可按 `kind` 查询；`KindOf` 对未知 action 原样返回）。
- `Detail` 仅含维度、上限、已用、窗口、超限动作、层级与 ref；**不含任何密钥/凭据**。
- 告警类（soft/warn 超限）记 `quota_degrade`；硬拒绝/硬超限记 `quota_exceeded`。

## 8. 性能与一致性

- 写路径：所有台账/策略变更走条件写 CAS；冲突重试有上限，耗尽或后端不支持条件写返回 503（fail-closed），绝不静默成功。
- 读路径：策略带 TTL 内存缓存（`AGENTTEAMS_QUOTA_POLICY_CACHE_MS`，默认 2000ms），策略变更主动失效；台账读取为单对象读。
- 并发不超发：规则检查在 CAS 写入前于同一对象最新版本上执行；压测用例 `internal/quota/service_test.go`（两个服务实例共享同一存储，100 并发争抢上限 5/10，接受数严格 ≤ 上限）。
- 多副本：所有状态在对象存储，无进程内单点计数。

## 9. 降级与提示文案原则

- 超限错误必须带 `dimension/limit/used/window/resetAt/action` 与可操作文案（升级额度 / 清理空间 / 联系管理员）。
- 任务暂停沿用 persist 机制：写明原因、保留已完成步骤与在途提交、不删除已验收结果；`quota_paused` 提示「团队 Token 额度已用尽，请联系管理员提高额度后恢复监测」。
- 计量不可用不得伪装成功：`task persist` 缺数据保持 `usage_unavailable` 并延后；额度存储失败返回 503 而非放行。

## 10. 已知限制

- 策略目前存对象存储（非 CRD），需要 `quota/` 前缀参与备份/恢复；后续向 `QuotaPolicy` CRD 迁移。
- 未接入独立的管理员配额查询「总览页」数据聚合接口（前端可用 `/quotas/status` + `/usage` 组合）。
- `endpoint` / IM 的维度继承通过 `team` 查询参数可选传入；Endpoint/IMChannel 暂无自动团队归属。
- 资源删除时 `usage.*` 与 `storage.*` 累计量不自动回落（`storage.taskArtifactsBytes` 可按需通过 metering 负增量校正）；`resources.agents` 删除会释放预留。
- 网关权威请求级限流（Higress 插件）与 `MCP 工具调用` 执行点为 P1；P0 提供对账接口与口径。
