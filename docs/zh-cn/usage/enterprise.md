# 企业微信接入与 Agent 发布

在现有 AgentTeams 工作区 `https://agents.example.org/dashboard/` 使用企业功能。请将示例域名换成实际 HTTPS 入口。企业微信是工作区登录页中的一个选项，已有管理员账号仍可登录。

| 工作区入口 | 功能 |
|---|---|
| 成员与团队 → 组织架构 | 查看完整组织树、预览同步、按主部门授权 |
| 资产中心 → 版本与发布 | 管理 Endpoint、生产版本、回滚、调用密钥和访问范围 |
| 资产中心 → MCP 工具授权 | 设置每个 Agent 能调用的工具 |
| 观测与治理 → 登录会话 | 强制退出、撤销临时令牌 |
| 工作台 → 我的服务 | 员工访问已授权服务，企微登录用户可签发短期令牌 |

### 配套构建

AgentTeams 和 agentteams-dashboard 各自使用 `feat/enterprise-capabilities` 分支。将两个仓库放在相邻目录。在 AgentTeams 目录执行以下命令，从配套的 Dashboard 分支构建镜像。将镜像名换成自己的仓库和版本。

```bash
AGENTTEAMS_UNIFIED_ENTRY=1 make build-dashboard \
  DASHBOARD_CONTEXT=../agentteams-dashboard \
  DASHBOARD_IMAGE=agentteams/agentteams-dashboard:enterprise
```

请部署两个分支各自构建的镜像。使用统一入口，把 `/dashboard/` 原样转发给 Dashboard，把 `/api/` 原样转发给 Controller。保留原始 Host 和 HTTPS 协议信息。Dashboard 使用默认的服务端会话模式，保持 `DASHBOARD_STATELESS` 和 `AGENTTEAMS_AUTH_DISABLED` 关闭。单实例 Dashboard 重启会要求重新登录。企业功能开关与企微密钥只配置在 Controller，Dashboard 通过 `/api/v1/enterprise/options` 判断哪些功能可用。

## 首次启用

1. 在企业微信创建自建应用，记录 CorpID、AgentID 和应用 Secret。配置网页授权、企业微信登录和应用可信域名，并按企业配置放行 Controller 的出口 IP。回调地址使用 `https://agents.example.org/api/v1/enterprise/wecom/callback`。桌面浏览器走[企业微信 Web 登录](https://developer.work.weixin.qq.com/document/path/98152)，企微客户端内使用网页授权。
2. 将应用可见范围设为需要接入的组织，包含根部门和每一层上级。应用需要读取部门、各部门成员详情和单个成员详情。首次同步前确认服务端可以访问 `qyapi.weixin.qq.com`。核对返回字段可参考[部门列表](https://s.apifox.cn/apidoc/docs-site/406014/api-10061586)和[部门成员详情](https://s.apifox.cn/apidoc/docs-site/406014/api-10061205)。
3. 使用已开启身份认证和 Matrix AppService 的 Controller。Helm 采用托管 Matrix。入口将 `/api/` 原样转发给 Controller，保留 Authorization、Cookie 和 Origin。关闭回调查询参数日志，避免记录临时授权码。同步和流式调用可能持续数分钟，代理应允许相应超时，并关闭 SSE 缓冲。
4. 在 Helm 发布所在命名空间创建下表中的 Secret。只把 Secret 名称写进 values。已有管理员凭据应留作首次接入和企微故障时的恢复入口。

| Secret 示例名 | 数据键 | 用途 |
|---|---|---|
| `teams-wecom` | `corpID`、`agentID`、`appSecret` | 自建应用，三个值都必填 |
| `teams-upstreams` | `targets.json` | 可选，预先登记远程 Agent 或 MCP |
| `support-auth` | `token` | 可选，单个托管镜像的调用令牌 |
| `support-tls` | `tls.crt`、`tls.key`、`ca.crt` | 可选，托管服务证书、私钥和签发 CA |

例如已有安全渠道下发的凭据文件时，确保每个源文件只含对应的值，无末尾换行。请勿将它们或真实的上游配置提交到仓库。

```bash
kubectl -n apps create secret generic teams-wecom \
  --from-file=corpID=/run/secrets/wecom/corpID \
  --from-file=agentID=/run/secrets/wecom/agentID \
  --from-file=appSecret=/run/secrets/wecom/appSecret
```

将以下配置合并到现有 values，保留原有服务地址、镜像仓库、存储和其他实例配置。Controller 镜像和 `dashboard.image.repository`、`dashboard.image.tag` 分别指向对应构建产物。

```yaml
controller:
  enterprise:
    enabled: true
    wecom:
      enabled: true
      existingSecret: teams-wecom
    # 配置了远程服务后再启用下一行；也可直接用 targets 内联 JSON
    # targetsSecret: teams-upstreams
```

直接运行 Controller 的部署可使用对应环境变量。请仅注入 Controller，并在更新 Secret 后重启读取环境变量的实例。

| 环境变量 | 说明 |
|---|---|
| `AGENTTEAMS_ENTERPRISE_ENABLED` | `true` 启用，默认关闭并且不注册企业路由 |
| `AGENTTEAMS_WECOM_CORP_ID`、`AGENTTEAMS_WECOM_AGENT_ID`、`AGENTTEAMS_WECOM_SECRET` | 三项一起配置，启用企微 |
| `AGENTTEAMS_WECOM_ENABLED` | 显式启用或关闭企微登录 |
| `AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS` | 自动同步周期（秒），`0` 表示手动 |
| `AGENTTEAMS_ENTERPRISE_TARGETS` | 可选，内容与 `targets.json` 相同 |
| `AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS` | 可选，由 Helm 生成的托管镜像清单 |

### 第一次同步与管理员

1. 用已有 L1 管理员账号登录 Dashboard，展开「成员与团队」。工作区会沿用当前账号的 Controller 权限。
2. 在「组织架构」点击「预览同步」。核对根部门、层级、在职人数和待停用人员。解决所有问题后点击「确认同步」。首次同步没有部门规则，普通新员工以 L3 创建，默认不授予 Worker。
3. 点击部门后选择「部门授权」，选择一组团队或一组 Agent，重新预览并确认。团队对应 L2，指定 Worker 对应 L3。取消部门授权后，该部门回到无 Worker 授权的 L3。原有显式团队成员和团队管理关系由项目原有规则另行管理，调岗时应一起核对。
4. 等待成员从「开通中」转为「在职」，即可使用企业微信登录。点姓名可查看完整组织路径、企业微信账号、权限级别和 Human 资源名。需要企微管理员时，使用现有管理员管理流程明确授予该 Human L1。没有任何部门或负责人会自动获得 L1。
5. 另在「资产中心 → 版本与发布 → 访问设置」勾选允许调用生产 Endpoint 的主部门。团队和 Worker 的管理授权与生产接口调用权限分开设置。

如需独立验证 Controller API，可使用已有管理员 Matrix 访问令牌。Kubernetes 中也可使用已配置的管理员 ServiceAccount。仅在该账号已存在且你有权为其签发短期凭据时，使用以下方式验证管理员身份。请按实例配置调整命名空间、资源前缀和 `AGENTTEAMS_AUTH_AUDIENCE`，不要将令牌输出到共享日志。

```bash
BASE=https://agents.example.org/api/v1/enterprise
ADMIN_TOKEN="$(kubectl -n apps create token agentteams-admin --audience=agentteams-controller --duration=15m)"
curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" "$BASE/me"
```

确认响应中的 `admin` 为 `true` 后再进行管理操作。管理结束后执行 `unset ADMIN_TOKEN`。嵌入式部署可由管理员使用实例本身的 Controller 凭据，不需要安装 kubectl。

## 组织同步规则

- 一个 Controller 对应一个企业。保存完整部门树，每人只存一个 `departmentId`。按企业和 UserID 识别成员，姓名变化不会创建新账号。
- 优先取 `main_department`。列表缺失主部门且员工属于多个部门时，单次同步对该账号补查一次 `user/get`。仅有一个部门时可以直接使用它。无法确认主部门、部门不在可见范围、树缺失上级或有环时，先修复上游数据。不会按返回顺序猜测。
- 「负责人」仅表示其在主部门的标记。树中的人数为直属在职人数。「包含下级部门」只改变浏览范围，权限不向下继承。同一员工不会因兼任重复显示或取得其他部门的权限。
- 搜索部门时会保留匹配部门的上级路径。部门更名或移动后保留原来的 Endpoint 授权。部门删除并完成同步后，即使新部门复用编号也需重新授权。
- 定时同步发现可见范围缩小、读取失败或授权异常时，组织架构页会显示提示。重新预览并完成同步后，提示消失。
- 同步只更新本实例管理的企微 Human。非企微账号保留，同一企业身份冲突时停止同步。在职的 L1 保留显式授予的管理员权限。其他同步账号的团队和 Worker 范围以部门规则为准。
- 调岗重算权限并使旧会话失效。停用、离职或经确认移出可见范围后，账号保留用于审计，撤销登录与资源访问，房间移除由原有协调器异步执行。恢复时按当前主部门重新授权，需重新登录，已移除的 L1 权限不会自动恢复。
- 第一次完整人工同步后才可定时应用。定时同步处理明确的禁用状态。人员消失、部门移除、空通讯录、全员停用、上次部分失败等情况要求管理员复核。可见范围缩小时应先确认原因，避免误停。显式离职与上次成功同步之间存在时间窗口，紧急情况先从「登录会话」强制退出。
- 提交时重新读取企微并核对预览版本。过期或并发修改会返回冲突。写入中断时保留待应用的规则和已成功写入的成员。重新预览剩余变更再确认即可。进程异常退出后最多等待 6 分钟再预览。同步没有跨多个 Human 的原子事务。

### 登录会话

授权成功后 Controller 用有效期 60 秒的一次性 HttpOnly 票据将用户送回 `/dashboard/api/auth/wecom/`。Dashboard 服务端兑换票据，创建原有工作区会话。票据不能直接调用业务接口。浏览器不会收到 AppService 凭据或用户的长期 Matrix 令牌。管理员在「登录会话」撤销登录后，原登录的后续请求会被拒绝。

浏览器会话使用 Secure、HttpOnly Cookie。登录时会复核企微账号状态及主部门。每次 API 验证会读取当前 Human，重新计算访问范围。企微登录后可在「我的服务」签发最多 30 分钟的 `ates_` 令牌，按本人权限调用 Controller 的 Bearer 接口。它不会延长登录时间，也不能用来签发下一枚令牌。退出浏览器会话会同时使派生令牌失效，管理员也可以单独撤销一枚令牌。

访问 Controller 中需要 Matrix 身份的聊天、房间文件或时区接口时，服务端先核对企微身份派生出的 Matrix 用户，再通过 AppService 代表本人访问。原有房间成员检查仍然生效。`ates_` 令牌不能直接登录 Matrix 或替代 Dashboard 会话。

## 发布生产 Endpoint

### 选择部署目标

| 目标 | 前提 |
|---|---|
| 已有 Worker | 使用内置 Higress 的 Docker 托管 Worker。先按 [Worker API 发布](worker-api.md) 开启域名和密钥，创建版本时填写 `atw_` 密钥。 |
| 远程 Agent | 保持原运行环境，在 `targets.json` 指定 HTTPS 聊天地址、模型、Bearer 令牌和同源健康检查地址。 |
| 托管镜像 | 在本项目 Helm Chart 配置独立的 HTTPS 容器，可按 CPU 自动扩缩，见下节。 |

`targets.json` 示例中的令牌需在密钥管理系统替换。请求不能传入任意上游地址。远程地址不得包含账号、查询串或片段，健康检查使用同源 GET，必须返回 2xx，不跟随重定向。

```json
{
  "help-v1": {
    "kind": "remote",
    "url": "https://help.example.org/v1/chat/completions",
    "healthUrl": "https://help.example.org/health",
    "model": "support",
    "token": "REPLACE_WITH_SERVICE_TOKEN"
  },
  "files": {
    "kind": "mcp",
    "url": "https://tools.example.org/mcp",
    "token": "REPLACE_WITH_MCP_TOKEN"
  }
}
```

### 托管自定义镜像

该方式适合已实现聊天接口的无状态服务。镜像自行提供业务逻辑。每个版本建议使用独立别名、镜像摘要、令牌和证书，以便保留可回滚的旧服务。将下面的 `managedAgents` 合并到之前的 `controller.enterprise` 下。示例摘要需换成仓库返回的真实值。

```yaml
controller:
  enterprise:
    managedAgents:
      support-v1:
        image: registry.example.org/support@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
        model: support
        tokenSecret: support-auth
        tlsSecret: support-tls
        # configSecret: support-env  # 可选，业务专属环境变量
        autoscaling:
          enabled: true
          minReplicas: 1
          maxReplicas: 4
          targetCPU: 70
```

- 容器以 UID/GID 65532 启动，根文件系统只读，`/tmp` 可写，不挂载 ServiceAccount 令牌。使用 `PORT=8443`、`TLS_CERT_FILE` 和 `TLS_KEY_FILE` 提供 HTTPS。`GET /health` 供探针访问，只返回健康状态。`POST /v1/chat/completions` 必须校验 Bearer 对应的 `AGENTTEAMS_AGENT_TOKEN`。如需额外配置，使用独立的业务 Secret。
- 对于 release 名 `agentteams`、命名空间 `apps` 的默认配置，证书 DNS SAN 应包含 `agentteams-agent-support-v1.apps.svc`。修改名称时先运行 `helm template`，以 Controller 的 `AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS` 中的 `service` 为准。Controller 只读取该服务的 `ca.crt` 和调用令牌，不读取其 TLS 私钥。
- Chart 创建 ClusterIP Service 和允许同命名空间 Controller 访问的入站 NetworkPolicy。需使用支持[网络策略](https://kubernetes.io/docs/concepts/services-networking/network-policies/)的网络插件，并检查其他策略是否另行放行。无需配置 VPC。
- 启用 [HPA](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/) 需要 CPU 指标和 CPU request。默认请求 250m CPU、256Mi 内存，可通过 `resources` 调整。关闭自动扩缩时可改用 `replicas`，默认 1。此开关只控制托管镜像的副本数量，已有 Worker 和外部服务沿用各自的扩缩机制。

### 版本与调用

1. 在「资产中心 → 版本与发布」新建 Endpoint，例如 `support`，填写 `v1.0.0`，选择目标，创建候选版本。名称以小写字母开头，最多 48 位。一个 Endpoint 最多保留 128 个不可覆盖的版本。
2. 点击「发布」。只有健康检查成功后才切换新请求。发布 Worker 会验证网关配置及调用凭据。上线后可设置主部门、每个 Controller 实例的并发上限（默认 8，范围 1 至 256）和独立的系统调用密钥。上游自身的并发限制仍然有效。
3. 在「我的服务」测试对话。系统集成使用单独的 `atk_` 密钥，签发后仅显示一次。密钥只适用于所属 Endpoint，有效期 1 至 365 天，最多 32 枚。请分应用签发，轮换完成后吊销旧密钥。
4. 新版本上线后可一键回滚至上一个生产版本，或重新发布任意仍可用的历史版本。回滚只改变路由指向。Worker UID、域名、Spec，远程 URL、模型、健康检查或托管镜像摘要变化后，需要新版本。避免原地替换同一 URL 背后的代码。旧目标已删除或健康检查失败时不会切换。
5. 「下线」停止接受新调用。正在处理的请求可以继续完成，原密钥保留到到期或吊销。下线企业 Endpoint 不会关闭原有 Worker 直连地址。需要完全停服时也要关闭或隔离原始入口。

```bash
curl -fsS https://agents.example.org/api/v1/enterprise/endpoints/support/v1/chat/completions \
  -H "Authorization: Bearer $ENDPOINT_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"support","messages":[{"role":"user","content":"你好"}],"stream":false}'
```

`model` 必须等于 Endpoint 名，支持 1 至 64 条纯文本消息，末条角色为 `user`。响应头 `X-AgentTeams-Version` 标明版本。请求由调用方携带历史。达到并发上限返回 429，目标变更或不可用时拒绝调用。Controller 不会自动重放可能已经计费的调用。

## MCP 工具授权

1. 在 `targets.json` 登记服务并启用 Higress 统一入口。确认 Worker 能访问网关的 `/api/`，并支持为可信网关地址附加自己的 Consumer 密钥。
2. 在「MCP 工具授权」选择服务、Worker 和具体工具。Controller 读取上游实时报出的工具，写入名为 `ent-<服务名>` 的受管绑定。上游凭据留在 Controller。修改 Worker Spec 后，关联该 Worker 的旧发布版本需要重新核对并创建新版本。
3. 代理同时过滤 `tools/list` 和 `tools/call`。撤销时先关闭调用权限，再清理绑定。若 Worker 更新冲突，刷新并重新操作。已存在的其他直连 MCP 服务仍受各自策略控制，接入时应一起检查并移除不需要的旁路授权。原有人工审批要求继续生效。

## 企业智能体团队共享

管理员（L1）可以把一个企业智能体共享给一个或多个团队，让团队成员在原有 `accessibleTeams` / `accessibleWorkers` 与企微部门规则之外获得增量访问。可共享对象为已有 Worker（`agentKind=worker`）或托管 Agent（`agentKind=managed`，即托管镜像或登记的托管部署目标）。共享不削弱原有权限，也不会让原范围内的用户降级。

| 权限 | 效果 |
|---|---|
| `read` | 团队在资源列表和共享智能体列表中可见该智能体，可读取其 MCP 工具授权策略，但不能调用。 |
| `use` | 包含 `read`，并可调用以该智能体为生产版本的已上线 Endpoint，或通过 MCP 代理调用共享 Worker（仍需工具授权），同时可在可用服务列表中看到相关 Endpoint。 |

- 共享产生的用量归集到借用团队：共享 Endpoint 调用按 `Endpoint → Team → Org` 继承并执行最严规则，使用事件带团队归属；共享 MCP 工具调用按 `Worker → Team → Org` 记账。
- 写入共享、修改权限、取消共享均为管理员操作并写入审计（`enterprise_agent_share_create/update/delete`）。L2/L3 只读，且只能看到本团队或被分配 Worker 的共享记录；查询非本人团队返回 403。
- 修改和删除必须携带最新 `revision`，并发冲突返回 409；重复创建同一共享返回 409；团队或智能体不存在时创建失败（团队 400、智能体 404）。

```bash
# 共享给团队，permission 取 read 或 use
curl -fsS -X POST "$BASE/agent-shares" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"agentKind":"worker","agentName":"support","team":"sales","permission":"use"}'

# 查询某智能体被哪些团队共享；查询某团队的共享智能体
curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" "$BASE/agent-shares/worker/support"
curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" "$BASE/teams/sales/agents"

# 调整权限或取消共享（revision 取自创建/上次更新的返回）
curl -fsS -X PUT "$BASE/agent-shares/worker/support/sales" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"permission":"read","revision":"SHARE_REVISION"}'
curl -fsS -X DELETE "$BASE/agent-shares/worker/support/sales?revision=SHARE_REVISION" \
  -H "Authorization: Bearer $ADMIN_TOKEN"
```

Dashboard 对接用的完整字段、权限矩阵和错误码见 `docs/design/enterprise.md` 第 8 节。

## 多源数据同步

管理员可通过配置化同步源把多种 IM（内置企业微信、钉钉、飞书，以及可扩展注册的 IM 适配器）、数据库（PostgreSQL、MySQL、人大金仓 KingbaseES、SQL Server）和 HTTP API 中的部门与人员同步到组织架构。每个同步源独立管理自己的部门与成员，可与既有企业微信组织同步并存。所有 `sync-sources` 接口仅管理员可访问（Controller 管理员或 `permissionLevel=1`），写操作写入审计。

Dashboard 的「组织管理」页面内置「数据同步源」管理面板（列表、新建/编辑/删除、手动执行、差异预览、运行历史），同步结果与既有组织架构统一展示：只要配置了任一同步源（或企业微信），组织页即加载数据；`GET /resources` 的 `syncSources` 字段返回已配置同步源数量。

| 方法与路径（相对 `/api/v1/enterprise`） | 操作 |
|---|---|
| `GET /sync-sources` | 列出同步源（凭据仅返回 `credentialsSet`，不返回明文） |
| `POST /sync-sources` | 创建同步源；同 ID 返回 409 |
| `GET /sync-sources/{id}` | 查看单个同步源与最近一次运行 |
| `PUT /sync-sources/{id}` | 更新同步源；可带 `revision`，过期返回 409；`credentials` 中 `""` 删除字段、`"***"` 保留原值 |
| `DELETE /sync-sources/{id}?revision=` | 删除同步配置及凭据；已同步的组织数据保留 |
| `POST /sync-sources/{id}/sync` | 手动执行同步，可选 `{"dryRun":true}` 只计算差异 |
| `POST /sync-sources/{id}/preview` | 预览差异（不落库、不写 Human） |
| `GET /sync-sources/{id}/runs` | 查看运行历史（最新在前，最多保留 100 条） |

示例：配置一个企业微信同步源并预览、执行同步。

```bash
curl -fsS -X POST "$BASE/sync-sources" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{
    "id":"hr-wecom",
    "name":"企业微信总部",
    "kind":"im",
    "provider":"wecom",
    "options":{"rootDepartmentId":"1"},
    "credentials":{"corpId":"CORP_ID","corpSecret":"CORP_SECRET"},
    "scope":{"departmentIds":["1"],"includeDisabled":false},
    "schedule":{"intervalSeconds":3600}
  }'

curl -fsS -X POST "$BASE/sync-sources/hr-wecom/preview" \
  -H "Authorization: Bearer $ADMIN_TOKEN"
curl -fsS -X POST "$BASE/sync-sources/hr-wecom/sync" \
  -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' -d '{}'
```

IM 同步源：`kind:"im"`。企业微信 `provider:"wecom"` 凭据 `corpId`/`corpSecret`；钉钉 `provider:"dingtalk"` 凭据 `appKey`/`appSecret`（自建应用，需通讯录读取权限）；飞书 `provider:"feishu"` 凭据 `appId`/`appSecret`（需开通通讯录读取权限，`user_id_type=user_id`）。均可选 `options.apiBase` 覆盖 API 地址、`options.rootDepartmentId` 指定同步起始部门。

数据库同步源使用 `kind:"database"`、`provider:"postgres"`、`"mysql"`、`"kingbase"`（人大金仓，复用 PostgreSQL 协议）或 `"sqlserver"`，在 `credentials` 中放 `dsn`（或 `password` + `options.host/database/user`），并在 `options` 中提供 `departmentsQuery`、`usersQuery`；HTTP API 同步源使用 `kind:"api"`、`provider:"http"`，配置 `options.url`（或 `departmentsUrl`+`usersUrl`）与 `mapping` 字段映射，凭据支持 `token`、`apiKey` 或 `username`/`password`。凭据只保存在企业 SecretStore（`sync-<id>`），不会进入状态文档或接口响应。

同步运行时按 `mapping` 规范化外部数据，按 `scope.departmentIds` 过滤部门子树；部门 ID 从 `1000000` 起稳定分配，成员按现有部门授权规则计算权限与团队，缺失人员会停用并撤销企业会话。`schedule.intervalSeconds > 0` 且 `enabled=true` 时会按周期自动执行。上游读取或数据校验失败返回 502 并在运行历史中记录失败；配置变更、状态并发写入等冲突返回 409。完整字段、内置适配器参数与扩展接口见 `docs/design/enterprise.md` 第 9 节。

## 管理 API 与排障

下表路径相对于 `/api/v1/enterprise`。管理员脚本使用既有 Controller 管理员 Bearer 令牌。写操作使用 JSON。客户端遇到 409 时应重新读取并核对变化。

| 方法与路径 | 操作 |
|---|---|
| `GET /me`、`POST /session/token`、`POST /logout` | 当前访问范围、签发本人短期令牌、退出 |
| `GET /sessions`、`DELETE /sessions/{id}` | 查看有效登录和强制退出 |
| `GET /organization`、`GET /resources` | 组织、成员、已保存的规则及可授权资源 |
| `POST /organization/preview` | `{}` 复用规则，`{"rules":[]}` 清空，或指定 `{"rules":[{"departmentId":2,"teams":["finance"]},{"departmentId":3,"workers":["design"]}]}` |
| `POST /organization/sync` | 同一组规则加预览返回的 `revision`。涉及人员停用或部门移除时，人工确认后加 `"confirmOffboarding":true` |
| `GET /endpoints` | 管理员可见版本和密钥元数据，普通成员仅可见获授权的在线服务 |
| `POST /endpoints/{name}` | `action` 取 `stage`、`publish`、`rollback`、`disable`、`access`、`worker-key`、`key-create` 或 `key-revoke`。首次创建外需携带最新 `revision` |
| `GET /mcp`、`GET /mcp/{server}/tools`、`PUT /mcp/{server}/{worker}` | 策略、发现工具和保存 `{"revision":"…","tools":["read"]}`。空工具列表撤销授权 |
| `GET /agent-shares`、`POST /agent-shares` | 查看可见共享记录（L2/L3 仅本团队/本人范围）；管理员创建共享 |
| `GET /agent-shares/{kind}/{name}`、`GET /teams/{team}/agents` | 查询某智能体被哪些团队共享、某团队的共享智能体列表 |
| `PUT /agent-shares/{kind}/{name}/{team}`、`DELETE /agent-shares/{kind}/{name}/{team}?revision=…` | 管理员修改权限或取消共享，需携带当前 `revision` |
| `GET/POST /sync-sources`、`GET/PUT/DELETE /sync-sources/{id}` | 配置化多源数据同步源管理（管理员） |
| `POST /sync-sources/{id}/sync`、`POST /sync-sources/{id}/preview`、`GET /sync-sources/{id}/runs` | 执行/预览同步与查询运行历史 |

以首次发布 `support` 为例，以下三个请求分别创建候选版本、发布和授权。使用上一个成功响应里的 `revision` 替换占位符，并把示例部门编号改成 `GET /organization` 里实际的主部门编号。请求发往 `POST /endpoints/support`。

```json
{"action":"stage","target":"help-v1","version":"v1.0.0","note":"首个生产版本"}
```

```json
{"action":"publish","version":"v1.0.0","revision":"STAGE_REVISION"}
```

```json
{"action":"access","departments":[2],"maxConcurrent":8,"revision":"PUBLISH_REVISION"}
```

排查时先查看 Controller 审计中的 `wecom_login_denied`、`organization_sync_blocked`、`organization_sync_partial`、`endpoint_*`、`mcp_*`、`enterprise_agent_share_*` 和 `enterprise_sync_source_*`。同步失败先检查企微可见范围、可信 IP、应用 Secret 及 Matrix AppService 状态；多源同步失败可在 `GET /sync-sources/{id}` 的 `lastError` 和 `GET /sync-sources/{id}/runs` 中查看具体错误。登录回来提示请求无效时，检查回调源、HTTPS、Cookie、代理访问路径和系统时间。

企业状态保存在本实例命名空间内带 `agentteams.io/enterprise-record` 标签的 Secret 和 Human 资源中。系统调用密钥和会话令牌仅保存摘要，供 Controller 访问上游的 Worker 凭据需要可恢复保存。限制 Secret 读取权限，配置[静态加密](https://kubernetes.io/docs/concepts/configuration/secret/)并保护备份。关闭 `enterprise.enabled` 会停用入口和定时同步，保留已有记录与 Human。需要撤销权限时，应先下线服务、吊销密钥、撤销绑定与用户授权，再关闭功能。

### 目录同步保护与存储容量（企业基础止血版）

- 企业状态与会话文档的读写采用一致的 8 MiB 边界，超过限制即明确拒绝而非截断。已有超限文档不会自动截断/覆盖，需先备份并人工检查；大规模目录/会话仍需后续按实体拆分。
- 企业对象存储要求支持真正原子的 If-Match / If-None-Match。无法提供严格条件写入的后端不会降级成“先读后无条件覆盖”；相关变更会失败并需调整存储方案。所有 Controller 必须同步升级，不能与旧版并行执行目录同步。
- 传统企微同步、多源目录正式同步、同步源新增/修改/删除使用同一个持久协调保护。管理员可通过组织接口查看 `syncOperationKind`、`syncOperationStartedAt`；运行时竞争返回 409。预览仍然只读。
- 如果进程退出或身份变更已经尝试后发生异常，保护可能继续保留。此时不要手工删除一个“看起来过期”的锁，也不要直接重复提交。Human CR、Matrix 和企业状态没有跨系统事务，自动过期抢占可让旧请求继续修改身份。
- 恢复步骤：停止所有旧版和新版 Controller 的目录写入并确认在途身份请求已终止；备份 `enterprise/state.json`、相关会话记录和受影响的 Human CR，检查并核对实际 Matrix 身份状态以及预期组织架构；确认当前保护拥有者已经停止、变更已经核实后，在隔离副本验证仅清除 `syncOperation` 字段的恢复方案，再由管理员使用对象存储的严格条件写入针对已核验版本执行恢复。不要删除整个状态文档。重启后先预览核对，再明确批准需要的组织同步和人员停用。此版不会自动清除遗留锁或宣称部分身份事务已回滚。
- Endpoint 按控制器实例计算的在途并发数不会因降低上限而清零。多副本使用全局统一配额时仍需配置相应策略；Endpoint 自身的全局并发上限及流式代理不包含在本轮修复范围。
