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
  callers see only accessible teams/workers), `GET /endpoints` (filtered),
  `GET /mcp` (admin full; scoped callers see policies for visible workers),
  `POST /endpoints/{name}/v1/chat/completions` (including owning `atk_`),
  `POST /mcp/{server}/mcp` (MCP proxy; workers use their own identity),
  `.../matrix/*` (enterprise session token required).
- Administrator only (Controller admin or Human `permissionLevel == 1`):
  `organization/preview`, `organization/sync`, `sessions*` (list/revoke),
  `endpoints` mutations, `mcp/*` grants/tool discovery,
  `cloud/*` / `remote-agents/*` / `images/*` mutations, `autoscale/*`.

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
- `GET /resources` -> `{"teams":[...],"workers":[{"name","published"}],"targets":{...},"deployTargets":{...},"mcpServers":[...],"wecom":true,"syncIntervalSeconds":3600}`.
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
execution and state-cache concurrency. `internal/server/enterprise_handler_test.go`
verifies route mounting, middleware RBAC, `atk_` route restriction and
key-authenticated chat invocation.
