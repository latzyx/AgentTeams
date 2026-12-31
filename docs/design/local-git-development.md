# 本地 Git 开发 P0 闭环（Repository + GitBroker）

状态：**P0 已实现**（仓库注册、每 execution 独立分支/worktree、prepare/status/diff/commit、权威 v2 记录、审计与旧 `branch` 兼容）。
范围说明：`merge / rollback / publish(PR)` 与保护分支审批门、Provider 适配器属于 P1；本文件描述 P0 契约与安全护栏。

## 1. 模型与存储

### 1.1 `Repository` CRD（`agentteams.io/v1beta1`）

- Go 类型：`agentteams-controller/api/v1beta1/repository_types.go`
- CRD：`agentteams-controller/config/crd/repositories.agentteams.io.yaml`（Helm 同步：`helm/agentteams/crds/`）
- `metadata.name` 即 API 里的 `repo` 标识（DNS 子域名，如 `acme-web`）。

```yaml
apiVersion: agentteams.io/v1beta1
kind: Repository
metadata: { name: acme-web }
spec:
  source:
    kind: remote | local-path | local-import   # internal-bare 预留 P1
    url: "https://git.example.com/acme/web.git" # remote
    path: "/abs/path/to/repo-or-bundle"          # local-path / local-import(bundle)
  defaultBranch: main
  authRef: { kind: credential|secret, name: git-acme-web } # 只引用，不含凭据值
  allowedTeams: [alpha]
  protectedBranches: ["main", "release/*"]       # 缺省即 main / release/*
  worktreeMode: true                             # P0 只支持 true
  sync: { mirror: true, lfs: false }             # P0 不支持 LFS（lfs=true 拒绝）
  limits: { maxMirrorBytes: 2147483648, maxRepoBytes: 0, maxDiffBytes: 1048576 }
status:
  reachable: true
  defaultBranchHead: "<40-hex sha>"
  lastFetchAt: "2026-12-31T22:00:00Z"
  message: ""
```

限制与校验（注册/更新时执行，失败返回 400）：

- `remote` URL 只允许 `https/http/ssh/git` 或 scp-like 形式；**拒绝带 userinfo 的 URL**（凭据不得内联，统一通过 `authRef` 引用）。可达性探测执行 `git ls-remote --symref <url> HEAD`（20s 超时）。
- `local-path` / `local-import` 必须是绝对路径；`local-path` 探测要求路径为有效 git 仓库且存在 HEAD；`local-import` 的 `path` 为 `.bundle` 文件，执行 `git bundle list-heads` 校验。
- `authRef.kind` 只能 `credential|secret`，`name` 只做引用名格式校验；凭据值不进入 CR、权威文档、API 响应、审计或日志（P0 不做凭据注入，P1 由凭据层/网关注入）。
- `limits` 非负；`maxMirrorBytes` 在 mirror 克隆/更新后按目录大小强制（超限返回 413，新建 mirror 会被清理）。
- `allowedTeams` 为空表示不限制团队（仅内部/任务侧读取时允许）；非空时 prepare/commit 要求团队在列表中，否则 403 并审计。
- `protectedBranches` 支持精确匹配与 glob（`path.Match`）；`main`、`master`、`release/*` 始终默认保护；任务分支必须匹配 `agentteams/<team>/<mainTaskId>/<executionId>`。

### 1.2 权威开发记录 v2

位置：`teams/<team>/shared/development/<mainTaskId>.json`（与旧 v1 同路径）。

```json
{
  "version": 2,
  "taskId": "parent",
  "repositories": [{
    "repo": "acme-web",
    "source": "local-path",
    "base": { "ref": "main", "sha": "<baseSha>" },
    "executions": [{
      "executionId": "t1",
      "worker": "dev",
      "branch": "agentteams/alpha-team/parent/t1",
      "baseSha": "<baseSha>",
      "headSha": "<headSha>",
      "state": "prepared|committed",
      "commits": [{ "sha": "<sha>", "message": "feat: ...", "author": "AgentTeams Worker", "at": "RFC3339" }],
      "dirty": false,
      "updatedAt": "RFC3339"
    }],
    "publications": []
  }],
  "observations": [ /* 旧 POST /api/v1/tasks/{id}/branch 上报的展示型快照，原样保留 */ ]
}
```

- 写入仅由 GitBroker（Controller 侧 handler）执行：进程内 per-document 互斥 + OSS 条件写（ETag `PutObjectIfMatchStrict`），最多 3 次重试；失败返回 409，不静默成功。
- 旧 v1 文档读取时归一化为 v2（旧 `repositories` 条目进入 `observations`，不提升为权威字段）；新的权威写入会产生 v2 文档。
- 旧 `POST /api/v1/tasks/{id}/branch` 载荷保持兼容：首次仍写 v1 文档；遇到 v2 文档时只合并到 `observations`，**不覆盖** `repositories` 权威字段与 `version: 2`。

### 1.3 分支与 worktree 约定

- 分支：`agentteams/<team>/<mainTaskId>/<executionId>`（`executionId` 默认等于任务 id；请求里显式传入时必须等于路径 `{id}`）。
- mirror：`<AGENTTEAMS_GIT_ROOT>/mirrors/<repo>.git`（bare mirror；`remote` 克隆/`fetch --tags`，`local-path` 仅从本地路径克隆/拉取，`local-import` 从 bundle 克隆/拉取）。
- worktree：`<AGENTTEAMS_GIT_ROOT>/worktrees/<mainTaskId>/<executionId>/<repo>`。
- 重复 `prepare` 幂等：若权威记录已有该 execution，复用记录中的 `baseSha`/分支，并在 worktree 丢失时按记录重建；否则解析 `baseRef`（缺省 `defaultBranch`）的 SHA 后创建。
- `AGENTTEAMS_GIT_ROOT` 未设置时默认为 `<os.TempDir()>/agentteams-git`。**P0 部署限制**：worktree 位于 Controller 进程可见的根目录；单机/嵌入式安装需把该目录（或其卷）以相同路径挂到 Worker，Worker 才能在 worktree 内运行 coding CLI；远端/K8s 多节点由 P1 `git-runner` 执行并把 worktree 注入 Worker（Worker 只拿挂载/同步目录）。

## 2. 控制面 API 契约（供前端 Git 面板）

所有接口走统一认证/鉴权/错误体 `{"message": "..."}`；任务相关接口沿用 `team-meta` 任务归属与 active execution 校验（Worker 需带 `X-AgentTeams-Process-ID` 且为当前 execution 归属者；跨团队按 W4 隐藏为 404）。

### 2.1 Repository 管理（L1 admin/manager；读按 `allowedTeams` 收敛）

| 方法/路径 | 请求体 | 成功响应 | 说明 |
|---|---|---|---|
| `POST /api/v1/repositories` | `{"name":"acme-web","spec":{...}}`（也接受 `metadata.name`） | `201` + Repository 对象（含 `status.reachable/defaultBranchHead/lastFetchAt`） | 名称冲突 409；探测失败 400 `repository unreachable: ...`；审计 `git_repo_register` |
| `GET /api/v1/repositories` | — | `200 {"items":[Repository...]}` | 非 admin：仅返回 `allowedTeams` 命中调用者团队的仓库 |
| `GET /api/v1/repositories/{name}` | — | `200` Repository | 越权/不存在统一 404 |
| `PUT /api/v1/repositories/{name}` | `{"spec":{...}}` | `200` Repository | 重新探测可达性；名称不可变；冲突重试 3 次；审计 `git_repo_update` |
| `DELETE /api/v1/repositories/{name}` | — | `200 {"deleted":true,"name":"..."}` | 审计 `git_repo_delete`；不删除已有 worktree/mirror（P1 GC） |

权限：`create/update/delete` 仅 `admin/manager`（authorizer `repository` 资源）；`human/team-leader` 允许 `get/list`，handler 按 `allowedTeams` 过滤并 404 隐藏；`worker` 无直接读权限（任务流程内由 handler 读取）。

### 2.2 任务 Git（prepare/status/diff/commit）

#### `POST /api/v1/tasks/{id}/git/prepare`

请求：`{"repo":"acme-web","executionId":"<optional, must equal id>","baseRef":"main"}`

成功 `200`：

```json
{
  "taskId": "parent", "executionId": "t1", "worker": "dev", "repo": "acme-web",
  "branch": "agentteams/alpha-team/parent/t1",
  "baseRef": "main", "baseSha": "<40-hex>", "headSha": "<40-hex>",
  "worktree": "/.../worktrees/parent/t1/acme-web", "state": "prepared"
}
```

- 权限/校验：任务 active plan execution + 归属 + 未 superseded + 仓库 `allowedTeams`；仓库不存在 404；非允许团队 403；受保护分支 403。
- 副作用：`git_prepare` 审计；权威 v2 记录 upsert（幂等）；mirror 初始化/刷新；worktree 创建。
- 失败：无效输入 400、受保护/越界 403、冲突 409、大小超限 413。

#### `GET /api/v1/tasks/{id}/git/status?repo=&executionId=`

成功 `200`：

```json
{
  "taskId": "parent", "version": 2,
  "repositories": [ /* 权威 v2 记录（含 executions/commits/publications） */ ],
  "observations": [ /* 旧 v1/legacy 上报快照 */ ],
  "live": [{
    "repo": "acme-web", "executionId": "t1", "worktree": "...",
    "observation": {
      "branch": "agentteams/...", "headSha": "<sha>", "dirty": false,
      "commits": [{"sha":"...","message":"...","author":"AgentTeams Worker","at":"..."}],
      "files": [{"path":"feature.txt","additions":1,"deletions":0}]
    }
  }]
}
```

- 读取权限：任务读权限（human/leader 限本团队，跨团队 404）；不触发任何写 git 操作；worktree 不存在时 `live[].error` 给出原因。
- 文档不存在时返回空 `repositories: []`（200）。

#### `GET /api/v1/tasks/{id}/git/diff?repo=&executionId=`

成功 `200`：

```json
{
  "taskId":"parent","repo":"acme-web","executionId":"t1","branch":"agentteams/...",
  "baseSha":"...","headSha":"...",
  "files":[{"path":"feature.txt","additions":1,"deletions":0,"binary":false}],
  "diff":"diff --git a/feature.txt b/feature.txt ...",
  "truncated": false
}
```

- 基于 `git diff --no-color --no-ext-diff --no-renames --unified=3 <baseSha>...HEAD`；输出上限取 `Repository.spec.limits.maxDiffBytes`（缺省 1 MiB，硬上限 4 MiB），超限截断并置 `truncated=true`；文件统计最多 512 条。
- 未准备该 execution 返回 404；worktree 丢失 409。

#### `POST /api/v1/tasks/{id}/git/commit`

请求：`{"repo":"acme-web","executionId":"<optional, must equal id>","message":"feat: ...","paths":["feature.txt"]}`（`paths` 为空表示提交全部已跟踪/未跟踪改动，最多 1000 条）

成功 `200`：

```json
{
  "taskId":"parent","executionId":"t1","repo":"acme-web","branch":"agentteams/...",
  "commit":{"sha":"<40-hex>","message":"feat: ...","author":"AgentTeams Worker","at":"RFC3339"},
  "headSha":"<40-hex>","dirty":false,"state":"committed"
}
```

- 校验：active execution/归属/仓库团队白名单/已 prepare 且分支匹配记录；提交信息 1..2000 字节且不含控制字符；路径为仓库相对路径、禁止 `.git` 段（大小写不敏感）、禁止 `..`/绝对路径/反斜杠/冒号；禁止 `.gitmodules` 与嵌套仓库/子模块；逐级检查符号链接不得逃出 worktree。
- 执行：`git -c core.hooksPath=<devnull> -c commit.gpgsign=false ... add -A -- ...` + `git commit --no-verify --no-gpg-sign`；固定 author/committer `AgentTeams Worker <agentteams-worker@agentteams.local>`；无任何 push/merge 能力。
- 副作用：权威 v2 记录追加 commit、更新 `headSha/state/dirty`（CAS 最多 3 次）；审计 `git_commit`（仅含 task/execution/repo/branch/sha，不含提交正文）。
- 失败：无改动 409 `nothing to commit`；路径/逃逸 403（审计 `git_path_denied`）；保护分支/分支不匹配 403（审计 `git_protected_branch_denied`）；未 prepare 409；超限 413；输入错误 400。

### 2.3 审计事件

通过现有 `internal/audit` 写入 `audit/<YYYY-MM-DD>.jsonl`（`GET /api/v1/audit` 可查）：

| Action | 触发 |
|---|---|
| `git_repo_register` / `git_repo_update` / `git_repo_delete` | 仓库 CRUD |
| `git_repo_denied` | 仓库存在但团队不在 `allowedTeams` |
| `git_prepare` | prepare 成功 |
| `git_commit` | commit 成功 |
| `git_protected_branch_denied` | prepare/commit 命中保护分支或分支不匹配 |
| `git_path_denied` | commit 路径非法/越界/子模块被拒 |

审计 Detail 只含受控摘要（repo/task/execution/branch/sha），不写凭据、URL userinfo、提交正文或 diff 内容。

## 3. Worker 侧 helper 与技能

- Go CLI：`agentteams-controller/cmd/agentteams-git`（`make build-git`，Controller/Embedded 镜像安装到 `/usr/local/bin/agentteams-git`）；同时内置于 `agt git ...`（`cmd/agt/git_cmd.go`），复用 `internal/gitcli`。
- 环境变量：`AGENTTEAMS_CONTROLLER_URL`（默认 `http://localhost:8090`）、`AGENTTEAMS_AUTH_TOKEN` / `AGENTTEAMS_AUTH_TOKEN_FILE`、`AGENTTEAMS_PROCESS_ID`（作为 `X-AgentTeams-Process-ID`）。
- 子命令：
  - `agentteams-git prepare <task-id> --repo <repo> [--base-ref <ref>] [--execution-id <id>]`
  - `agentteams-git status <task-id> [--repo <repo>] [--execution-id <id>]`
  - `agentteams-git diff <task-id> [--repo <repo>] [--execution-id <id>]`
  - `agentteams-git commit <task-id> --repo <repo> --message <text>|--message-file <file> [--paths a,b]`
- 技能更新：`manager/agent/skills/git-delegation-management/SKILL.md`、`manager/agent/worker-skills/git-delegation/SKILL.md` 改为薄指引（prepare/status/diff/commit + 安全约束）；`coding-cli-management` / `coding-cli` 技能改为在 prepare 返回的 worktree 内运行，并提供 `run-coding-cli.sh --git-branch/--git-commit-before/--git-commit-after` 可选参数写入 `runs.jsonl`；`coding-runs` API 透传 `branch/commit_before/commit_after`（可选字段，旧记录兼容）。

## 4. 安全护栏汇总

1. 凭据只以 `authRef` 引用；拒绝 URL 内嵌 userinfo；响应/审计/文档/日志不回显凭据。
2. `.git` 永不镜像进共享工作区/对象存储；worktree 位于独立 git root；工具不提供复制 `.git` 到共享区的路径。
3. 路径拒绝 `.git/**`（大小写不敏感）、`..`、绝对路径、Windows 盘符/ADS、控制字符；提交前逐级解析符号链接并确认目标位于 worktree 内。
4. 子模块/嵌套仓库与 `.gitmodules` 默认拒绝。
5. 禁用 hooks（`core.hooksPath=<devnull>` + `--no-verify`）、禁用 gpg 签名、固定 author/committer、`GIT_TERMINAL_PROMPT=0`、`GIT_CONFIG_NOSYSTEM=1`、`GIT_CONFIG_GLOBAL=<devnull>`。
6. 分支命名空间强制 `agentteams/<team>/<task>/<exec>`；保护分支 `main/master/release/*` 与仓库 `protectedBranches` 永久拒绝任务写入；无 push/force-push 接口。
7. 任务归属与 active execution 校验复用 `task_branch.go` 的 admission/ownership/superseded/assignment 检查；跨团队读按 404 防探测。
8. P0 不实现 merge/rollback/publish，因此不存在绕过审批的合并/发布路径；这些操作后续由控制面 + 验收/审批门执行。
9. 配额联动（`storage.gitMirrorBytes`、暂停时只读）延后到 P0-1 额度底座合入后的 P1 挂接；当前仅实现仓库自身 `limits.maxMirrorBytes` / `maxDiffBytes`。

## 5. P0 已知限制 / 遗留

- **执行位置**：P0 的 git 操作在 Controller 侧 GitBroker 执行；Worker helper 调用 API 并以返回的 worktree 路径工作。单机/嵌入式部署需共享 `AGENTTEAMS_GIT_ROOT` 挂载；K8s 多节点/远端执行由 P1 `git-runner` 收拢（Worker 只拿 worktree 挂载/同步目录）。
- **凭据注入**：`authRef` 仅登记引用，P0 未在远程 fetch 时注入凭据（远程仓库需在 Controller 侧已配置可读方式或使用 local-path/local-import）；P1 接凭据层/网关。
- **未实现**：merge / rollback / conflict resolve / publish(PR) / internal-bare / `agt repo import/export` 完整版 / Dashboard 前端页面（前端可在本 API 契约上实现仓库页与研发工作台 Git 只读面板）。
- **local-import**：P0 仅支持指向 `.bundle` 文件的路径导入，未实现上传向导与增量 bundle。
- **配额**：未接 `storage.gitMirrorBytes` 额度维度，仅有仓库自身 limits。
- **GC**：删除 Repository 不清理 mirror/worktree；重复 prepare 复用分支/worktree，不自动删除旧 execution。
