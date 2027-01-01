# Enterprise Edition API (Opt-in)

This document defines the backend contract for the opt-in enterprise
capabilities under `/api/v1/enterprise`, together with their exact
implementation status. It is the source of truth shared with the Dashboard
implementation (`agentteams-dashboard`).

The enterprise API is **disabled by default**. Enable it explicitly with
`AGENTTEAMS_ENTERPRISE_ENABLED=1`; additional capabilities have their own
flags (see Configuration). Helm exposes these settings under
`controller.enterprise.*` and `dashboard.enterpriseEnabled`; the local
installer still relies on container environment variables (see Deployment notes).

## Implementation status

| Capability | Status | Notes |
|------------|--------|-------|
| Enterprise SSO login + org directory sync | Implemented (WeCom adapter; requires explicit configuration) | Synced Humans carry `spec.identitySource{issuer:"wecom",subject:<userId>}` and are provisioned through the `external_sso` identity source (no legacy initial password). Offboarding calls `EnsureDeactivated` (Matrix account deactivation) and revokes enterprise sessions. |
| Enterprise session + API tokens (`ates_`) | Implemented | Persisted at `enterprise/sessions.json` with ETag conditional writes when object storage is configured, so multiple controller replicas share sessions, tickets and login states; falls back to in-memory storage without object storage. |
| Agent inbound auth + Endpoint invocation keys (`atk_`) | Implemented | `atk_` is accepted only on the owning endpoint's chat-completions route. |
| Endpoint release management (`/endpoints`, chat completions) | Implemented | Workers must have Worker API publication enabled. Publishing a Worker API through the existing page stores the issued `atw_` invocation key in the secret store, and Endpoint `stage` reuses it automatically (no manual copy); chat invocations route through the configured AI gateway using the published Worker domain and `atw_` key. |
| Permission levels & scoped reads | Implemented | Admin (L1) has full read/write; L2/L3 read organization/resources/tool-grants bounded by `accessibleTeams`/`accessibleWorkers` and WeCom rule-derived scopes; all enterprise mutations are written to the shared audit trail. |
| MCP tool-level authorization policies | Implemented (enforced proxy) | Flag `AGENTTEAMS_ENTERPRISE_MCP_ENABLED`. Policies are stored, validated against discovered tools, and enforced by the Controller MCP proxy (`POST /api/v1/enterprise/mcp/{server}/mcp`): `tools/call` is denied unless explicitly granted for that worker, `tools/list` is filtered to granted tools. Workers must route their MCP endpoint through this proxy to be intercepted. |
| Autoscaling policy / status | Implemented (Worker executor) | Flag `AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED`. Computes the desired replica count and applies it to managed Worker CRs (waking Sleeping workers / sleeping excess unprotected Running workers) on `POST /autoscale/evaluate` and via the background reconcile loop. Published Workers are never forced to sleep. |
| Cloud hosting + enterprise VPC | Configurable adapter; local provider only | Flag `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED`. `Service.Cloud` is a replaceable `CloudProvider` adapter; the default local provider records attachments and reports connectivity without provisioning real cloud network resources. A real cloud provider adapter is required before production use. |
| Remote agents / custom images | Implemented remote forwarding; image hosting registry-only | Flag `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED`. Remote agents are callable as Endpoint targets and their bearer token is stored in the secret store (not `state.json`). Custom images are validated registration records exposed as managed deployment targets; building/running image containers is not implemented in the controller. |
| Enterprise agent team sharing (`agent-shares`) | Implemented (Workers and managed Agents) | Administrator-managed shares grant a team `read` or `use` access to a Worker or managed Agent. Shares are additive to `accessibleTeams`/`accessibleWorkers` and WeCom rule scopes (union, never narrowing). Shared usage is attributed to the borrowing team in the quota hierarchy. |
| Multi-source directory sync (`sync-sources`) | Implemented (IM wecom/mock, database postgres/mysql, HTTP API; extensible registry) | Administrators configure multiple directory sources (IM, SQL database, HTTP API) with field mapping, scope filters, schedules and write-only credentials in the secret store. Manual and scheduled runs diff and apply departments/members to the organization, write Human CRs, revoke offboarded sessions, record run/diff history and audit events. |

All responses are JSON. Errors are `{"error":"<message>"}` with an appropriate
HTTP status (400/401/403/404/409/429/502/503). Request bodies must be a single
JSON value; trailing data after the first object is rejected with 400.

## Configuration

| Env | Default | Meaning |
|-----|---------|---------|
| `AGENTTEAMS_ENTERPRISE_ENABLED` | `false` | Enable the enterprise service, routes and `ates_`/`atk_` authenticator. |
| `AGENTTEAMS_ENTERPRISE_MOCK` | `false` | Explicit development/test mock mode. Required for any mock IdP/directory and mock response fallbacks. Must not be enabled in production. |
| `AGENTTEAMS_WECOM_MOCK` | `false` | Local mock WeCom IdP/directory. Honoured only together with `AGENTTEAMS_ENTERPRISE_MOCK=1`; otherwise ignored with a log warning. |
| `AGENTTEAMS_WECOM_CORP_ID`, `AGENTTEAMS_WECOM_AGENT_ID`, `AGENTTEAMS_WECOM_SECRET` | — | Real WeCom self-built app credentials. |
| `AGENTTEAMS_WECOM_ENABLED` | derived | Explicitly disable/enable WeCom when credentials exist. |
| `AGENTTEAMS_WECOM_API_BASE` | `https://qyapi.weixin.qq.com` | WeCom API base. |
| `AGENTTEAMS_WECOM_OAUTH_BASE` | `https://open.weixin.qq.com` | WeCom OAuth authorize base. |
| `AGENTTEAMS_WECOM_ROOT_DEPARTMENT` | `1` | Root department id for directory user listing. |
| `AGENTTEAMS_WECOM_REDIRECT_URL` | derived from request host | Explicit OAuth callback URL. |
| `AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS` | `0` | Advisory auto-sync cadence exposed in `/resources` (`0` = manual). |
| `AGENTTEAMS_ENTERPRISE_DASHBOARD_URL` | `/dashboard` | Dashboard base path for login redirects. |
| `AGENTTEAMS_MATRIX_DOMAIN`, `AGENTTEAMS_MATRIX_URL` | deployment defaults | Matrix domain and homeserver URL used by login/proxy. |
| `AGENTTEAMS_ENTERPRISE_TARGETS` | `{}` | JSON map `name -> {kind:"remote"|"managed", url, token, image, vpc, model, healthUrl}`. |
| `AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS` | — | Helm-generated managed Agent inventory (`alias -> {service,image,model}`); per-alias `AGENTTEAMS_MANAGED_<ALIAS>_TOKEN` and `_CA` provide its bearer token and private trust root. |
| `AGENTTEAMS_ENTERPRISE_MCP_ENABLED` | `false` | Mount/allow MCP tool-grant and enforced proxy routes. |
| `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED` | `false` | Mount/allow cloud/VPC/remote-agent/image routes. |
| `AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED` | `false` | Mount/allow autoscale policy and executor routes. |

WeCom is enabled when credentials are complete, or when both
`AGENTTEAMS_ENTERPRISE_MOCK=1` and `AGENTTEAMS_WECOM_MOCK=1` are set. Mock mode
is ignored when real WeCom credentials are configured (they are mutually
exclusive) and `AGENTTEAMS_WECOM_MOCK=1` alone is ignored without the global
mock flag.

## Authentication

When `AGENTTEAMS_ENTERPRISE_ENABLED=1`, the controller authentication chain
accepts:

1. Enterprise session/API tokens: `ates_` + 43 base64url chars.
2. Kubernetes ServiceAccount tokens (existing admin/manager/worker path).
3. Matrix access tokens (existing Human path).
4. Endpoint invocation keys: `atk_` + 43 chars, accepted **only** on
   `POST /api/v1/enterprise/endpoints/{name}/v1/chat/completions` where `{name}`
   is the owning endpoint. Every other route (`/me`, `/session/token`,
   `/logout`, `/matrix/*`, admin routes, etc.) rejects `atk_` with 403. There
   is no `atep_` compatibility prefix.

The composite authenticator short-circuits a previously verified Matrix token
by looking the Matrix authenticator up by type and checking its cache — this
is independent of the number/order of authenticators, so adding the enterprise
authenticator does not cause a TokenReview for every Matrix request.

### Why `ates_` sessions exist alongside Matrix tokens

Matrix tokens already authenticate users to Controller APIs, but the WeCom SSO
flow happens in the Controller and the Dashboard needs a controller-issued
session that (a) can be revoked immediately on logout/offboarding, (b) supports
issuing short-lived derived API tokens bounded by the parent session, and
(c) carries enterprise permission changes re-resolved from the Human CR on
every request. `ates_` is therefore the enterprise login/session layer; the
Matrix token is obtained through the identity source for the Matrix proxy and
is not a general-purpose enterprise API credential.

Convergence plan: the session store is intentionally small and isolated
(`Service.sessions`); if the platform standardises on Matrix tokens for
Dashboard API calls, `ates_` can be narrowed to the SSO handshake/ticket flow
and removed from general API authentication. Until then it remains the
documented contract, and every session is re-validated against its Human CR
and revoked on offboarding.

Per-route authorization:

- Public (when feature enabled): `GET /options`, `GET /wecom/login`,
  `GET /wecom/callback`, `GET /wecom/mock/authorize` (mock mode only),
  `POST /wecom/exchange`.
- Any authenticated caller (`ates_`, SA, Matrix): `GET /me`, `POST /logout`,
  `POST /session/token`, `GET /organization` (admin full; scoped callers see
  only their own member and department), `GET /resources` (admin full; scoped
  callers see only accessible teams/workers plus shared Agents),
  `GET /agent-shares` (admin full; scoped callers filtered to their team/own
  scope), `GET /agent-shares/{kind}/{name}` (filtered),
  `GET /teams/{team}/agents` (admin any team; scoped callers own teams only),
  `GET /endpoints` (filtered, including services backed by a shared Agent the
  caller's team can use),
  `GET /mcp` (admin full; scoped callers see policies for visible workers),
  `POST /endpoints/{name}/v1/chat/completions` (including owning `atk_`),
  `POST /mcp/{server}/mcp` (MCP proxy; workers use their own identity),
  `.../matrix/*` (enterprise session token required).
- Administrator only (Controller admin or Human `permissionLevel == 1`):
  `organization/preview`, `organization/sync`, `sessions*` (list/revoke),
  `agent-shares` create/update/delete, `endpoints` mutations,
  `mcp/*` grants/tool discovery,
  `cloud/*` / `remote-agents/*` / `images/*` mutations, `autoscale/*`,
  `sync-sources*` (all operations, including list/get/runs).

Human permission levels follow the existing controller scale: `1` admin,
`2` team-scoped, `3` worker-scoped. Enterprise sessions resolve their current
level from the Human CR on every request, so org changes apply immediately to
existing sessions. Every enterprise mutation (org sync, endpoint actions,
session revocation, MCP grants, VPC/remote/image changes, autoscale changes)
is recorded through the shared audit client (`/api/v1/audit`).

## 1. Enterprise login and directory sync

### Endpoints

- `GET /options` -> `{"wecom": boolean}` (public, polled by dashboard login page).
- `GET /wecom/login` -> 302 to the IdP authorize URL (mock: `/api/v1/enterprise/wecom/mock/authorize?state=...`).
- `GET /wecom/callback?code=&state=` -> validates state, resolves identity, matches
  an active synced member, sets one-use cookie
  `__Host-at-wecom-ticket=<43 chars>; Path=/; Secure; HttpOnly; SameSite=Lax; Max-Age=300`
  and redirects 303 to `<dashboard>/api/auth/wecom`; failures redirect to
  `<dashboard>/?reason=wecom`.
- `POST /wecom/exchange {"ticket":"..."}` -> one-use ticket exchange:
  `{"name","matrixUserId","token","permissionLevel","teams"}`.
  `name` is the Human CR name and `token` is an `ates_` browser session token.
- `POST /logout` (Bearer enterprise token) -> 204; revokes the browser session
  and every API token derived from it.
- `GET .../matrix/<matrix path>` -> Matrix CS API proxy for the web session,
  wrapped in the unified auth middleware. Only `/_matrix/client/*` and
  `/_matrix/media/*` paths are forwarded (others 404); forwards to
  `AGENTTEAMS_MATRIX_URL` with the session's Matrix token. Without a Matrix
  token it answers an offline mock only in explicit mock mode; otherwise 502.

### Organization API

Member shape (`GET /organization`):

```json
{
  "departments": [{"id": 1, "parentId": 0, "name": "总部", "order": 1}],
  "members": [{
    "departmentId": 2, "teams": ["ops"], "workers": [],
    "permissionLevel": 2, "name": "林晓", "userId": "lin",
    "human": "wecom-lin-2f48b8", "position": "工程师", "phase": "Active",
    "active": true, "leader": false
  }],
  "rules": [{"departmentId": 2, "teams": ["ops"]}],
  "incomplete": false, "pendingRules": [], "syncNotice": "", "syncedAt": "RFC3339"
}
```

Rule evaluation: a primary department rule may grant `permissionLevel: 1`
(admin), `teams` (level 2), or `workers` (level 3). Unmatched members get
level 3 with no scope. Members map to Human CR names
`wecom-<sanitized userId>-<hash6>` where `hash6` is the first 6 hex chars of
SHA-256 of the raw userId (stable across syncs; disambiguates ids that
sanitize to the same text). Synced Human CRs set
`spec.identitySource = {issuer: "wecom", subject: "<userId>"}`, which selects
the existing `external_sso` identity source (AppService mode required for
Matrix account creation; no initial password is written).

- `POST /organization/preview {"rules": [...] | null}` -> plan:
  `{"revision","departments","changes":[{"action","before?","after"}],"removed","total","rules","issues","needsConfirmation"}`.
  Actions: `create`, `transfer`, `update`, `suspend`, `restore`, `missing`.
  `needsConfirmation` is true when any member will be suspended or removed.
  Directory reads happen outside the state lock.
- `POST /organization/sync {"revision","rules","confirmOffboarding"}`:
  re-computes the plan and rejects a stale revision (409), validation issues
  (400), or offboarding without confirmation (400). Applies create/update and
  delete Human CRs outside the state lock; removed/suspended members have
  their Matrix account deactivated via the identity source
  (`EnsureDeactivated`) and their enterprise sessions revoked. A failure marks
  the state `incomplete` with `pendingRules` and `syncNotice`; the next
  preview/sync retries cleanly.
- `GET /resources` -> `{"teams":[...],"workers":[{"name","published"}],"targets":{...},"deployTargets":{...},"mcpServers":[...],"wecom":true,"syncSources":0,"syncIntervalSeconds":3600}`.
  `syncSources` counts configured multi-source sync sources so the dashboard
  organization page also unlocks without WeCom when any source exists.
  `published` reflects `agentteams.io/worker-api-domain` on the Worker.
  `deployTargets` contains only remote/managed targets; `mcpServers` lists MCP
  server names separately. `targets` is kept for dashboard compatibility and
  no longer lets an MCP server overwrite a deployment target of the same name.

Mock directory (`AGENTTEAMS_ENTERPRISE_MOCK=1` + `AGENTTEAMS_WECOM_MOCK=1`):
departments 总部(1) → 产品与研发(2) / 运营(3); users `wecom-admin`(dept 1),
`lin`(dept 2), `chen`(dept 3). Mock authorize redirects immediately with
`code=mock:<userId>`; when `user` is omitted it selects a synced active
non-administrator member (falling back to a non-admin mock user, never the
mock administrator). Users must be synced first before login.

## 2. MCP tool-level authorization — Enforced proxy

With `AGENTTEAMS_ENTERPRISE_MCP_ENABLED=1`:

- `GET /mcp` -> `[{"server","worker","tools":["echo"],"revision":"..."}]`
  (revoked policies keep `tools: []`). Scoped callers only see policies for
  workers visible to them.
- `GET /mcp/{server}/tools` -> `["echo","write"]` discovered from the shared
  MCP registry document `mcp-servers/<server>.json` via JSON-RPC
  `tools/list` over Streamable HTTP (JSON or SSE response, bounded pagination).
- `PUT /mcp/{server}/{worker} {"revision","tools":[...]}` -> saves the grant.
  `tools: []` revokes. Unknown tools are rejected (400), stale `revision` is
  rejected (409). Responses are `{"server","worker","tools","revision"}`.
  Administrator only, audited.
- `POST /mcp/{server}/mcp` (or `POST /mcp/{server}/workers/{worker}/mcp`) is
  the enforced execution proxy for MCP JSON-RPC requests. Authenticated as the
  Worker itself (SA token, worker name must match) or a scoped caller/admin
  naming a visible worker. `tools/call` is denied with HTTP 403 and JSON-RPC
  error `-32003` unless the tool is present in that worker's grant for the
  server; `tools/list` responses are filtered to the granted tool set; other
  JSON-RPC methods pass through. Grants are default-deny.

Workers must point their MCP server URL at the Controller proxy route for
tool calls to be intercepted; a Worker that still calls the gateway's
`/mcp-servers/<name>/mcp` endpoint directly bypasses the policy layer.

Inbound agent authentication is enforced by the shared Bearer token chain
(SA tokens, enterprise session tokens) plus Endpoint invocation keys for
external callers.

## 3. Sessions and autoscaling

Sessions:

- `GET /sessions` (administrator) -> `[{"id":"<32 hex>","kind":"browser|api","displayName","userId","issued","expires"}]`.
- `DELETE /sessions/{id}` (administrator, audited) -> 204; revoking a browser
  session also revokes its derived API tokens.
- `POST /session/token` -> `{"token":"ates_...","expires":"RFC3339"}`; max
  30 minutes, bounded by the parent browser session lifetime.
- With object storage configured, sessions, one-use tickets and login states
  are persisted at `enterprise/sessions.json` with optimistic concurrency
  (ETag conditional writes + bounded retries), so controller replicas share
  login state. Without object storage the in-memory store is used (single
  replica semantics).

Autoscaling (requires `AGENTTEAMS_ENTERPRISE_AUTOSCALE_ENABLED=1`; otherwise
routes are not mounted / handlers return 404):

- `GET /autoscale` -> `{"policy":{"enabled","minWorkers","maxWorkers","targetConcurrency","scaleIntervalSeconds"},"activeSessions","activeRequests","workers","desiredWorkers"}`.
  Semantics:
  - `activeSessions` is the live enterprise session count on this controller
    instance (browser sessions plus derived API tokens).
  - `activeRequests` is the live in-flight chat-completions count admitted by
    the endpoint concurrency gates on this controller instance.
  - `desiredWorkers` is the deterministic policy recommendation:
    `clamp(ceil(load / targetConcurrency), minWorkers, maxWorkers)` when
    `enabled` and `load > 0`, otherwise `minWorkers`, where
    `load = max(activeSessions, activeRequests)`.
  - `workers` is the current replica count reported by the
    `WorkerCounter` adapter (`Service.WorkerCounter`). With a Kubernetes client
    the cluster counter counts **all Worker CRs in the controller namespace**
    (not only enterprise-scaled replicas); without one (local embedded stack /
    tests) the deterministic local counter reports `desiredWorkers` immediately.
- `PUT /autoscale` -> updates the policy (validation 400 on invalid ranges;
  audited).
- `POST /autoscale/evaluate` -> returns the computed status and, when the
  policy is enabled, applies `desiredWorkers` through `Service.AutoscaleExecutor`.
  The default Kubernetes executor manages locally managed Worker CRs in the
  namespace (or only Worker CRs labelled
  `agentteams.io/enterprise-autoscale=true` when any exist): it wakes Sleeping
  Workers up to the target and puts excess unprotected Running Workers to
  sleep. Workers with `agentteams.io/worker-api-domain` (published Worker API)
  are never put to sleep. Response adds `applied: true` and `scaled: <count>`.
  A background loop (`RunAutoscaleLoop`) reconciles at the policy
  `scaleIntervalSeconds` cadence.

## 4. Cloud hosting and VPC — Configurable provider adapter

Requires `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED=1`. Administrator only; mutations
are audited.

- `GET /cloud` -> `{"provider":"mock","region":"local","hosting":"managed","vpcs":[{"id","name","cidr","region","provider","status","createdAt"}]}`.
- `POST /cloud/vpcs {"name","cidr","region"}` -> 201 VPC record (defaults
  `cidr=10.0.0.0/8`, `region=local`; CIDR validated; duplicate name 409).
- `DELETE /cloud/vpcs/{id}` -> 204.
- `GET /cloud/vpcs/{id}/connectivity` -> `{"id","status","cidr","region","provider","latencyMs"}`.

`Service.Cloud` is a `CloudProvider` interface (`Info`, `CreateVPC`,
`DeleteVPC`, `Connectivity`) with a local `mockCloudProvider` default. Replacing
the adapter replaces provisioning/connectivity behavior without changing the
API contract or persisted state. The default local provider performs no real
cloud network provisioning and reports `connected` / `latencyMs: 0`; a real
cloud provider adapter is a follow-up before production use.

## 5. Remote agents (keep original runtime)

Requires `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED=1`. Administrator only; mutations
are audited. Registered remote agents are callable as Endpoint deployment
targets (the Controller forwards chat-completions to the configured endpoint
URL with the bearer token).

- `GET /remote-agents` -> `[{"name","runtime","endpoint","vpcId","keepRuntime":true,"status","registeredAt"}]`
  (credentials are never returned).
- `POST /remote-agents {"name","runtime","endpoint","token","vpcId"}` -> 201.
  `name` matches `^[a-z0-9][a-z0-9-]{0,47}$`; `endpoint` must be http(s);
  `vpcId` must reference a registered VPC. Registers a `remote` deployment
  target visible in `/resources` and `/endpoints`. The token is stored in the
  secret store (`remoteAgent.tokenRef`), never in `state.json`.
- `DELETE /remote-agents/{name}` -> 204 (also removes the stored secret).

## 6. Custom image hosting

Requires `AGENTTEAMS_ENTERPRISE_CLOUD_ENABLED=1`. Administrator only; mutations
are audited. Registration records the image digest/endpoint and exposes it as
a `managed` deployment target; the Controller does not build or launch image
containers itself.

- `GET /images` -> `[{"name","image","digest","endpoint","status","createdAt"}]`.
- `POST /images {"name","image","digest","endpoint"}` -> 201; digest is read
  from `...@sha256:...` when omitted. Registers a `managed` deployment target.
- `DELETE /images/{name}` -> 204.

## 7. Release and Endpoint management

Endpoint view:

```json
{
  "name": "support", "active": "v1.0.0", "enabled": true,
  "previous": "v0.9.0", "revision": "rev-...",
  "departments": [2], "maxConcurrent": 8,
  "versions": [{"version":"v1.0.0","target":"remote-a","worker":"","note":"",
                "image":"","createdAt":"RFC3339"}],
  "keys": [{"id":"...","label":"app","expires":"RFC3339"}]
}
```

Write-only fields (worker key, key hashes, internal key references) are never
returned.

- `GET /endpoints` -> administrators see all endpoints; other callers see only
  enabled endpoints whose `departments` include their primary department.
- `POST /endpoints/{name}` with `{action, revision, ...}`:
  - `stage`: `{version, worker?, workerKey?, target?, note?}` stages a new
    version (target must be a registered remote/managed target; worker must
    exist, have Worker API publication enabled, and requires either `workerKey`
    or a previously issued `atw_` key stored by the Worker API publication
    flow). The key is stored in `SecretStore` (separate `enterprise/secrets/`
    object in production) and only a non-secret reference is kept in state.
    New endpoints start with `maxConcurrent=8`.
  - `publish`: `{version, revision}` requires the target to pass health
    preflight (a bounded-timeout probe of the target URL; unreachable hosts or
    5xx responses reject the publish with 400); sets `previous` to the prior
    active version and enables traffic.
  - `rollback`: `{revision}` republishes `previous`.
  - `disable`: `{revision}` stops new requests (keys are retained).
  - `worker-key`: `{version, workerKey, revision}` rotates the stored Worker
    key in the secret store.
  - `access`: `{maxConcurrent, departments, revision}` (1..256; departments must exist).
  - `key-create`: `{label, expiresInDays, revision}` -> `{"apiKey":"atk_...","revision"}`;
    returns the secret once. `revision` is required.
  - `key-revoke`: `{keyId, revision}` -> 200. `revision` is required.
  All mutations are optimistic-concurrency checked against `revision` (409).
- `POST /endpoints/{name}/v1/chat/completions` (OpenAI chat-completions shape):
  accepts the owning endpoint's `atk_` invocation key, an administrator, or a
  synced member whose primary department is granted. Requires `enabled`.
  Enforces `maxConcurrent` per Service instance (429 when full). Routes to the
  active version's Worker API endpoint (Bearer worker key) or to the deployment
  target's configured URL. A managed target without a URL returns 502 unless
  explicit `AGENTTEAMS_ENTERPRISE_MOCK=1`, in which case it returns a
  deterministic mock completion for local development.

Worker invocation adapter boundary: `Service.WorkerInvoker` is a replaceable
interface `Invoke(ctx, worker, keyRef, body)`. The application wires the
`GatewayWorkerInvoker`, which resolves the Worker's published domain
(`agentteams.io/worker-api-domain`), reads the `atw_` invocation key from the
secret store, and POSTs through the configured AI gateway with the Worker
domain in the Host header — reusing the existing Higress route, key-auth
consumer and gateway boundary. Deployments or tests may still inject a custom
`WorkerInvoker` or `HTTPWorkerInvoker`.

Known limitation: existing Workers published before this change do not have
their `atw_` key stored in the secret store. Rotate/replace their Worker API
key once (or supply `workerKey` at stage) to enable automatic reuse.

## 8. Enterprise agent team sharing

An administrator (L1) can share an enterprise Agent — an existing Worker
(`agentKind: "worker"`) or a managed Agent (`agentKind: "managed"`, from
`AGENTTEAMS_ENTERPRISE_MANAGED_AGENTS` or a registered custom image) — with
one or more Teams. Shares live in the enterprise state document
(`enterprise/state.json`, field `agentShares`) and are independent of
`accessibleTeams`, `accessibleWorkers` and WeCom department rules.

### Permission model

| Permission | Meaning |
|------------|---------|
| `read` | The team can see the Agent in `GET /resources` (Workers / `deployTargets` / `sharedAgents`) and read its MCP policy rows (`GET /mcp`). It cannot invoke the Agent. |
| `use` | Everything `read` grants, plus: call an enabled Endpoint whose active release targets the shared Agent, call the MCP tool proxy for a shared Worker (subject to its tool grants), and see that Endpoint in `GET /endpoints`. |

Overlay rules (additive union, never narrowing):

- Effective worker/MCP visibility is `existing scope` (`accessibleWorkers`, accessible
  teams, Team `workerMembers` / Worker `agentteams.io/team` label) **union**
  shares granted to the caller's teams. Existing access keeps its previous
  semantics and is not downgraded by a `read` share.
- A caller's sharing teams are their existing team scope (`accessibleTeams` /
  synced member teams) plus teams whose Team CR lists the caller in
  `spec.admin` or `spec.humanMembers` (matched by Human CR name or
  MatrixUserID). This lets an L3 Human who belongs to a team benefit from that
  team's shares without changing its existing `accessibleWorkers` scope.
- Administrator, WeCom department rules, `accessibleTeams`/`accessibleWorkers`
  and Endpoint `departments` ACLs all keep working unchanged. A caller
  authorized by a department ACL is not charged to a team; a caller authorized
  only through a shared Agent is charged to the team of the `use` share
  (deterministically the lexicographically first matching team when several
  apply).
- `use` is required for execution. A `read` share cannot invoke an Endpoint or
  the MCP proxy.

### Quota attribution

Usage created through a shared Agent is attributed to the borrowing team so
the existing strictest-wins hierarchy applies:

- Shared Endpoint chat completions keep the Endpoint subject and set `team` to
  the borrowing team. The quota chain is `[Endpoint/<name>, Team/<team>, Org]`
  for `concurrency.endpointRequests` and `usage.endpointInvocations`; usage
  events carry `team=<team>`, and the strictest rule among Endpoint, Team and
  Org applies.
- Shared MCP `tools/call` execution meters `usage.toolCalls` with subject
  `Worker/<worker>` and `team=<team>`, so the chain is
  `[Worker/<worker>, Team/<team>, Org]`.

### API contract

All paths are relative to `/api/v1/enterprise`. Responses are JSON; errors
use the shared `{"error":"<message>"}` shape (quota errors add the unified
`quota_exceeded` fields).

Share object:

```json
{
  "agentKind": "worker",
  "agentName": "w1",
  "team": "sales",
  "permission": "use",
  "revision": "share-1a2b3c4d5e6f",
  "createdAt": "2027-01-01T08:00:00Z",
  "updatedAt": "2027-01-01T08:10:00Z"
}
```

- `GET /agent-shares` -> `[AgentShare]`. Administrators see all shares; L2/L3
  see only shares whose team is in their team scope, or shares of a Worker in
  their `accessibleWorkers` (own scope). Read-only for L2/L3.
- `POST /agent-shares` (administrator, audited) body
  `{"agentKind":"worker|managed","agentName":"<name>","team":"<team>","permission":"read|use"}`
  -> `201 AgentShare`.
- `GET /agent-shares/{kind}/{name}` -> `[AgentShare]` for that Agent, filtered
  to the caller's readable scope. Invalid `kind`/`name` -> 400.
- `PUT /agent-shares/{kind}/{name}/{team}` (administrator, audited) body
  `{"permission":"read|use","revision":"<share revision>"}` -> `200 AgentShare`
  with a new `revision`.
- `DELETE /agent-shares/{kind}/{name}/{team}?revision=<share revision>`
  (administrator, audited) -> `204`.
- `GET /teams/{team}/agents` -> `[AgentShare]` shared with one team.
  Administrators may query any valid team name; scoped callers only teams
  they belong to (otherwise 403).

Validation and conflicts:

- `agentKind` must be `worker` or `managed`; `agentName`/`team` must be valid
  DNS-label style names (`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`);
  `permission` must be `read` or `use`; invalid input returns 400.
- The Team CR and the Agent must exist: missing team -> 400, missing
  Worker/managed Agent -> 404. Without a Kubernetes client, Worker/Team checks
  return 503.
- Creating a duplicate `(agentKind, agentName, team)` share returns 409.
- Update/delete require the current `revision`: missing revision -> 400, stale
  revision (including concurrent modification by another replica) -> 409,
  missing share -> 404. State saves keep the existing ETag conditional-write
  semantics.

`GET /resources` additions (backward compatible): each `WorkerResource` gains
optional `shared`/`permission` fields when the Worker is shared with the
caller's team; scoped `deployTargets`/`targets` include managed Agents shared
with the caller's teams; `sharedAgents` lists effective shared Agents as
`[{"agentKind","agentName","permission","teams":[...]}]` (admin view contains
all shares, scoped view only the caller's teams).

Audit actions: `enterprise_agent_share_create`,
`enterprise_agent_share_update`, `enterprise_agent_share_delete` with target
`<agentKind>/<agentName>` and detail `team=<team> permission=<permission>`.
Audit failures never block the mutation, matching other enterprise actions.

## 9. Multi-source directory sync (`sync-sources`)

Configurable directory sources let administrators sync departments and members
from multiple IM platforms, SQL databases and HTTP APIs into the same
enterprise organization shown by `GET /organization`. Every source owns its
synchronized records (departments/members carry source provenance), so multiple
sources can coexist with each other and with the legacy WeCom organization
sync.

### Permissions and routes

All `sync-sources` routes are administrator-only (Controller admin or Human
`permissionLevel == 1`); other callers receive `403`. Mounted when the
enterprise API is enabled (`AGENTTEAMS_ENTERPRISE_ENABLED=1`). All mutations are
recorded in the audit trail.

| Method & path (under `/api/v1/enterprise`) | Body / result |
|---|---|
| `GET /sync-sources` | `200 [SyncSourceView]` (redacted, sorted by id) |
| `POST /sync-sources` | `SyncSourceInput`; `201 SyncSourceView`; duplicate id `409` |
| `GET /sync-sources/{id}` | `200 SyncSourceView`; unknown `404` |
| `PUT /sync-sources/{id}` | `SyncSourceInput`; `200 SyncSourceView`; unknown `404`; stale `revision` or provider change `409` |
| `DELETE /sync-sources/{id}?revision=` | `204`; unknown `404`; stale revision `409` |
| `POST /sync-sources/{id}/sync` | optional `{"dryRun":false}`; `200 SyncRun`; upstream failure `502` |
| `POST /sync-sources/{id}/preview` | optional body ignored; equivalent to dry-run `sync`; `200 SyncRun` with `status:"preview"` |
| `GET /sync-sources/{id}/runs` | `200 [SyncRun]` newest first; unknown source `404` |

Error responses keep the shared shape `{"error":"<message>"}`. Status codes:
`400` invalid input/provider config, `401` unauthenticated, `403` non-admin,
`404` unknown source, `409` duplicate id / stale revision / concurrent state
write / source config changed during a run, `502` provider fetch or data
validation failure, `503` Kubernetes client unavailable when Human CRs must be
written. `dryRun` previews are not appended to run history; failed real runs
are appended with `status:"failed"` and `error`.

Audit actions: `enterprise_sync_source_create`, `_update`, `_delete`, `_sync`.

### Configuration model

`SyncSourceInput` (write-only credentials):

```json
{
  "id": "hr-wecom",
  "name": "企业微信总部",
  "kind": "im",
  "provider": "wecom",
  "enabled": true,
  "options": {"apiBase": "https://qyapi.weixin.qq.com", "rootDepartmentId": "1"},
  "credentials": {"corpId": "...", "corpSecret": "..."},
  "mapping": {
    "departmentId": "dept_id", "departmentParentId": "parent_id",
    "departmentName": "name", "departmentOrder": "order",
    "userId": "user_id", "userName": "name",
    "userDepartments": "dept_ids", "userMainDepartment": "main_dept",
    "userPosition": "position", "userLeader": "is_leader", "userActive": "active"
  },
  "scope": {"departmentIds": ["1"], "includeDisabled": false},
  "schedule": {"intervalSeconds": 3600},
  "revision": "optional-on-update"
}
```

- `id` is optional on `POST` (a `src-<12 hex>` id is generated). Explicit ids
  must match `^[a-z0-9][a-z0-9-]{0,63}$`. `kind` is `im`, `database` or `api`;
  `provider` is the adapter name registered for that kind. Changing
  `kind`/`provider` on an existing source is rejected with `409`.
- `enabled` defaults to `true`; it gates scheduled runs only, manual runs remain
  allowed.
- `schedule.intervalSeconds`: `0` (default) = manual only; otherwise `1` to
  `2592000` (30 days). The controller ticks scheduled sources every 30 seconds;
  a due source is claimed by persisting `lastAttemptAt` before fetching so
  overlapping ticks/replicas do not double-run it.
- Credentials are never stored in `state.json` and never returned. On update,
  an omitted `credentials` map keeps existing values, `""` deletes a field and
  `"***"` keeps the existing value (so a GET view can be PUT back). Values are
  stored in the enterprise SecretStore under `sync-<id>`; the state document
  only records credential field names.
- `SyncSourceView` returns the stored fields plus `credentialsSet`
  (`{"<field>": true}`) and `lastRun`. It also exposes runtime metadata
  `lastAttemptAt`, `lastRunAt`, `lastStatus`, `lastError`.
- `revision` is optional on `PUT`/`DELETE`; when supplied it must match the
  current revision or the request fails with `409`. Every successful update
  rotates it. `PUT` replaces `name`, `options`, `mapping`, `scope` and
  `schedule` with the submitted values (clients should send the full
  configuration, typically the GET view); `credentials` and `enabled` merge as
  described above.

### Providers

Providers are looked up by `kind/provider` in the global registry. Built-in
providers:

| Kind/Provider | Credentials | Options | Notes |
|---|---|---|---|
| `im/wecom` | `corpId`, `corpSecret` | `apiBase` (default `https://qyapi.weixin.qq.com`), `rootDepartmentId` (default `1`) | Wraps the existing WeCom directory client (`department/list` + `user/list` with `fetch_child=1`). Fixed schema; `mapping` ignored. |
| `im/mock` | — | — | Built-in mock directory; rejected with `400` unless `AGENTTEAMS_ENTERPRISE_MOCK=1`. |
| `database/postgres` | `dsn`, or `password` with options `host`/`database`/`user` | `departmentsQuery`, `usersQuery` (required), `host`, `port` (default 5432), `database`, `user`, `sslmode` (default `disable`), `timeoutSeconds` (1-120, default 15), `maxRows` (default 10000) | Uses `pgx/v5` stdlib driver. Queries must return department and user rows. |
| `database/mysql` | `dsn`, or `password` with options `host`/`database`/`user` | Same as postgres; `port` default 3306 | Uses `go-sql-driver/mysql` (`parseTime=true`, `charset=utf8mb4`). |
| `api/http` | `token` (Bearer), `apiKey` (header, default `X-API-Key`), or `username`+`password` (Basic) | `url` plus `departmentsPath`/`usersPath` (JSON dot paths, defaults `departments`/`users`), **or** `departmentsUrl` + `usersUrl` (arrays; optional `departmentsPath`/`usersPath`); `method` (`GET`/`POST`, default `GET`), `body` (JSON for POST, default `{}`), `apiKeyHeader`, `timeoutSeconds` (1-120, default 15) | 2xx JSON responses up to 4 MiB. |

`mapping` maps logical fields onto provider field names (dot paths supported
for HTTP JSON, case-insensitive fallback for SQL columns). Built-in defaults
for SQL/API rows when a mapping field is empty: departments `id`/`departmentId`
/`department_id`, `parentId`/`parent_id`, `name`, `order`/`sortOrder`/`sort_order`;
users `userId`/`user_id`/`id`, `name`, `departmentIds`/`department_ids`/
`departments`, `mainDepartmentId`/`main_department_id`/`departmentId`,
`position`, `leader`/`isLeader`, `active`/`enabled`/`status`. Lists accept JSON
arrays (`["d1","d2"]`), PostgreSQL array text (`{d1,d2}`) or comma/semicolon
separated strings. Booleans accept common `true/false`, `1/0`, `active/
disabled`, `在职/离职` spellings.

`scope.departmentIds` limits the sync to the listed external department ids and
all descendants; an unknown scoped id fails the run with `502`. Parent
references outside the scope become roots. Users outside the scoped departments
are treated as absent (existing members become `missing`/suspended). When
`scope.includeDisabled` is false (default), disabled provider users are treated
as absent; when true they are written as inactive/suspended members.

### Sync semantics

- **Department ids**: each source keeps a persisted external-id -> numeric id
  mapping in `state.json` (`syncDepartmentIds`). New ids are allocated from
  `1000000` upward, clear of legacy WeCom/API department ids, and remain stable
  across runs. Departments removed from the source are removed from the
  organization and reported in `diff.departmentsRemoved`.
- **Members**: members owned by a source carry `sourceId`. `userId` is the
  provider's external user id; `departmentId` is the mapped primary
  department; `teams`/`workers`/`permissionLevel` are derived from the current
  organization `rules` (same rule evaluator as WeCom sync). Human CR names are
  `sync-<sanitized userId>-<hash6>` where `hash6` hashes `sourceId + NUL +
  userId`, so sources never collide. Synced Human CRs set
  `spec.identitySource = {issuer, subject}` with `issuer:"wecom"` for
  `im/wecom` and `issuer:<sourceId>` for other sources, subject = user id, and
  `spec.note = "sync:<sourceId>:<userId>"`.
- Missing users are retained in `members` as inactive (`phase:"Suspended"`),
  their Human CR is deleted through `deleteHuman` (deactivating the Matrix
  identity via `DeactivateHuman`), and their enterprise sessions are revoked.
  Source runs apply suspensions automatically (no `confirmOffboarding` prompt);
  the source configuration is authoritative.
- **Diff actions** (`diff.changes[]`, same shape as organization preview):
  `create`, `update`, `transfer` (department changed), `restore`, `suspend`
  (provider returned the user as inactive), `missing` (user disappeared from
  the provider). Department diff arrays:
  `departmentsAdded`, `departmentsUpdated`, `departmentsRemoved`.
- **Run result** (`SyncRun`): `{id, sourceId, trigger:"manual"|"schedule",
  status:"preview"|"succeeded"|"failed", dryRun, actor, startedAt,
  finishedAt, durationMs, departments, members, diff, error}`. `departments`
  and `members` count the desired departments and active members from the
  provider snapshot. History is capped at the newest 100 runs across sources.
- A failed Human CR apply leaves the previously saved organization state
  untouched (Human writes are idempotent and retried on the next run) and
  records a failed run.
- Legacy `organization/sync` only manages members with empty `sourceId` and
  preserves source-owned departments/members, so both sync mechanisms can run
  side by side.
- Deleting a source removes its configuration and secret only; already-synced
  departments/members remain until another sync reconciles them.

### Extending providers

New platforms implement `enterprise.SyncProvider` and register themselves in
an `init()` (or at startup) with `enterprise.RegisterSyncProvider`; no service,
storage, route or handler change is required:

```go
type SyncProvider interface {
    Kind() string        // im | database | api (or another registered kind)
    Provider() string    // adapter name, e.g. "feishu" / "ldap"
    Validate(cfg *SyncSource, creds map[string]string) error
    Fetch(ctx context.Context, cfg *SyncSource, creds map[string]string) (*SyncDirectory, error)
}
```

`Fetch` returns `SyncDirectory{Departments []SyncDepartment, Users []SyncUser}`
with string external ids; the service applies normalization, scope filtering,
field defaults, id mapping, rules, Human CR writes and history. The built-in
adapters live in `internal/enterprise/sync_provider_{im,sql,http}.go`.

## Persistence and deployment notes

- Enterprise state is persisted as one JSON document at `enterprise/state.json`
  in object storage (`OSSStore`), using the same bucket as the controller; see
  `docs/design/state-and-storage-layers.md`. Secret endpoint Worker keys live
  under `enterprise/secrets/<ref>.json` (`OSSSecretStore`) and are never stored
  in `state.json`. When no object storage is configured an in-memory store is
  used.
- Reads use a short-TTL in-process state snapshot (`Service.cachedState`,
  2 s), so chat-completions and `atk_` authentication do not hit object storage
  per request; write paths still load under `stateMu`, save with optimistic
  concurrency and refresh the snapshot. Across replicas the snapshot can be up
  to 2 s stale (e.g. key revocation).
- `OSSStore` uses optimistic concurrency: `Load` records the document's ETag
  (reading the body with an ETag-bound range GET so the body and version cannot
  tear), and `Save` writes with a conditional PUT — `If-Match` with the loaded
  ETag, or `If-None-Match` for the initial creation. A concurrent write from
  another controller replica makes the precondition fail, which is returned as
  HTTP 409 (`{"error":"企业状态已被并发修改，请刷新后重试"}`) without overwriting
  the newer state; the caller must reload and retry. If the storage backend
  reports no ETag (or rejects conditional writes), `Save` fails closed instead
  of silently falling back to an unconditional overwrite.
- Sessions, one-use tickets and login states are persisted at
  `enterprise/sessions.json` when object storage is configured (ETag conditional
  writes with bounded conflict retries), so replicas share login state; without
  object storage they live in controller memory and are invalidated on restart.
  Session revocation and `POST /logout` are transitive across chained
  API-token derivations; the Matrix proxy re-validates the Human binding on
  every request so offboarded members lose access immediately.
- **Document storage is a temporary model**: Departments/Members/Policies/
  Endpoints/VPCs/RemoteAgents/Images/Autoscale live in one JSON document (8 MiB
  cap, no CRD schema/watch/GC). Only Human resources are Kubernetes CRDs. A
  future iteration should migrate long-lived resources to CRDs; until then the
  document is covered by the object-storage backup/restore notes.
- **Deployment integration**: the Helm chart exposes the enterprise settings
  under `controller.enterprise.*` (`enabled`, `mock`, `mcpEnabled`,
  `cloudEnabled`, `autoscaleEnabled`, `targets`, `dashboardURL`, and
  `wecom.*` including an optional `wecom.existingSecret` for credentials) and
  `dashboard.enterpriseEnabled`. The Dashboard serves login, endpoint
  invocation and enterprise APIs through same-origin Next.js proxy routes and
  supports both root-path and `/dashboard` deployments, so registering
  `/api/v1` at the gateway is optional (only needed for direct Controller API
  access or the default WeCom callback when `AGENTTEAMS_WECOM_REDIRECT_URL` is
  not set). Set `AGENTTEAMS_ENTERPRISE_DASHBOARD_URL` (or Helm
  `controller.enterprise.dashboardURL`) to the Dashboard base for SSO
  redirects. Shared object storage lets multiple Controller replicas share
  sessions; without object storage run a single Controller replica (or sticky
  sessions). The local installer (website repo) does not ship
  enterprise env templates yet; set the `AGENTTEAMS_*` variables directly.
- Rollback: set `AGENTTEAMS_ENTERPRISE_ENABLED=0` (routes and authenticator are
  no longer mounted) and optionally remove the `enterprise/` storage prefix.
  Enabling mock mode in production is explicitly unsupported.

## Verification

```bash
cd agentteams-controller
go test -race ./internal/enterprise/
go test ./internal/auth/ ./internal/controller/humanidentity/...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./internal/enterprise/ ./internal/server/
```

`internal/enterprise` covers organization preview/sync/offboarding (including
`identitySource` and offboarding deactivation), WeCom login and ticket
exchange, session issuance/revocation (including shared-storage replicas),
endpoint staging/publishing/rollback/access/keys/chat invocation, Worker
invocation via gateway `atw_` reuse, MCP tool discovery/grants/proxy
enforcement, scoped permission filtering, audit events, cloud provider
adapter, remote agents (secret-store credentials), custom images, autoscale
execution, state-cache concurrency, multi-source directory sync (CRUD and
credential redaction, mock IM, WeCom/DingTalk/Feishu IM adapters, HTTP API mapping, SQLite-backed SQL adapter
plus postgres/mysql/kingbase/sqlserver DSN builders, extensible provider registry, diffs and
offboarding, department rules, legacy-sync coexistence, scheduling and
concurrent runs), and enterprise agent team sharing (CRUD
validation, scoped share reads, additive resource/endpoint/MCP visibility,
and team-attributed quota usage). `internal/server/enterprise_handler_test.go`
and `internal/server/agent_share_handler_test.go`, `internal/server/sync_source_handler_test.go` verify route mounting,
middleware RBAC, `atk_` route restriction, key-authenticated chat invocation,
and the agent-share HTTP contract with audit, plus the sync-source HTTP contract.
