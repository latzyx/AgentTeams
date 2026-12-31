# Enterprise Edition API (AgentCore Parity)

This document defines the backend contract for the seven enterprise capabilities
implemented under `/api/v1/enterprise`. It is the source of truth shared with the
Dashboard implementation (`agentteams-dashboard`).

| # | Capability | Backend implementation |
|---|------------|------------------------|
| 1 | Enterprise SSO login + org directory sync | WeCom OAuth / directory adapters + `/wecom/*`, `/organization/*` |
| 2 | Agent inbound auth + MCP tool-level authorization | `ates_` session/API tokens, `atk_` endpoint keys, `/mcp/*` grant policies |
| 3 | Session management + autoscaling | `/sessions`, `/session/token`, `/autoscale` |
| 4 | Cloud hosting + enterprise VPC | `/cloud`, `/cloud/vpcs` (pluggable mock adapter) |
| 5 | Remote agent onboarding keeping its runtime | `/remote-agents` (`keepRuntime: true`) |
| 6 | Custom-image hosted high-code agents | `/images` (managed targets) |
| 7 | Production release + Endpoint management | `/endpoints`, `/endpoints/{name}`, OpenAI-compatible `/endpoints/{name}/v1/chat/completions` |

All responses are JSON. Errors are `{"error":"<message>"}` with an appropriate
HTTP status (400/401/403/404/409/429/502/503). Request bodies must be a single
JSON value; trailing data after the first object is rejected with 400.

## Authentication

The controller authentication chain (`internal/app`) accepts, in order:

1. Enterprise session tokens: `ates_` + 43 base64url chars (browser login
   sessions from WeCom SSO, or short-lived API tokens from `POST /session/token`).
2. Kubernetes ServiceAccount tokens (existing admin/manager/worker path).
3. Matrix access tokens (existing Human path).

Enterprise Endpoint invocation keys use `atk_` + 43 chars and authenticate only
the chat-completions route of the owning endpoint.

Per-route authorization:

- Public: `GET /options`, `GET /wecom/login`, `GET /wecom/callback`,
  `GET /wecom/mock/authorize`, `POST /wecom/exchange`.
- Any authenticated caller: `GET /me`, `POST /logout`, `POST /session/token`,
  `GET /endpoints` (filtered), `POST /endpoints/{name}/v1/chat/completions`,
  `.../matrix/*` (enterprise session token required).
- Administrator only (Controller admin or Human `permissionLevel == 1`):
  `organization/*`, `resources`, `sessions*`, `endpoints` mutations, `mcp/*`,
  `cloud/*`, `remote-agents/*`, `images/*`, `autoscale/*`.

Human permission levels follow the existing controller scale: `1` admin,
`2` team-scoped, `3` worker-scoped. Enterprise sessions resolve their current
level from the Human CR on every request, so org changes apply immediately to
existing sessions.

## 1. Enterprise login and directory sync

### Configuration

| Env | Meaning |
|-----|---------|
| `AGENTTEAMS_WECOM_MOCK=1` | Enable local mock IdP + directory (no WeCom account needed) |
| `AGENTTEAMS_WECOM_CORP_ID`, `AGENTTEAMS_WECOM_AGENT_ID`, `AGENTTEAMS_WECOM_SECRET` | Real WeCom self-built app credentials |
| `AGENTTEAMS_WECOM_API_BASE` | WeCom API base (default `https://qyapi.weixin.qq.com`) |
| `AGENTTEAMS_WECOM_REDIRECT_URL` | Explicit OAuth callback URL (default derived from request host) |
| `AGENTTEAMS_WECOM_SYNC_INTERVAL_SECONDS` | Advisory auto-sync cadence exposed in `/resources` (`0` = manual) |
| `AGENTTEAMS_WECOM_ENABLED=false` | Explicitly disable WeCom login |
| `AGENTTEAMS_ENTERPRISE_DASHBOARD_URL` | Dashboard base path for login redirects (default `/dashboard`) |
| `AGENTTEAMS_ENTERPRISE_TARGETS` | JSON map `name -> {kind:"remote"|"managed", url, token, image, vpc}` |

WeCom is enabled when credentials are complete or mock mode is set.

### Endpoints

- `GET /options` -> `{"wecom": boolean}` (public, polled by dashboard login page).
- `GET /wecom/login` -> 302 to the IdP authorize URL (mock: `/api/v1/enterprise/wecom/mock/authorize?state=...`).
- `GET /wecom/callback?code=&state=` -> validates state, resolves identity, matches
  an active synced member, sets one-use cookie
  `__Host-at-wecom-ticket=<43 chars>; Path=/; Secure; HttpOnly; SameSite=Lax`
  and redirects 303 to `<dashboard>/api/auth/wecom`; failures redirect to
  `<dashboard>/?reason=wecom`.
- `POST /wecom/exchange {"ticket":"..."}` -> one-use ticket exchange:
  `{"name","matrixUserId","token","permissionLevel","teams"}`.
  `name` is the Human CR name and `token` is an `ates_` browser session token.
- `POST /logout` (Bearer enterprise token) -> 204; revokes the browser session
  and every API token derived from it.
- `GET .../matrix/<matrix path>` -> Matrix CS API proxy for the web session
  (forwards to `AGENTTEAMS_MATRIX_URL` with the session's Matrix token; without
  a Matrix token it answers an offline mock: `/sync`, `/joined_rooms`,
  `/whoami`).

### Organization API

Member shape (`GET /organization`):

```json
{
  "departments": [{"id": 1, "parentId": 0, "name": "总部", "order": 1}],
  "members": [{
    "departmentId": 2, "teams": ["ops"], "workers": [],
    "permissionLevel": 2, "name": "林晓", "userId": "lin",
    "human": "wecom-lin", "position": "工程师", "phase": "Active",
    "active": true, "leader": false
  }],
  "rules": [{"departmentId": 2, "teams": ["ops"]}],
  "incomplete": false, "pendingRules": [], "syncNotice": "", "syncedAt": "RFC3339"
}
```

Rule evaluation: a primary department rule may grant `permissionLevel: 1`
(admin), `teams` (level 2), or `workers` (level 3). Unmatched members get
level 3 with no scope. Members map to Human CR names `wecom-<sanitized userId>`
(width-preserved across syncs).

- `POST /organization/preview {"rules": [...] | null}` -> plan:
  `{"revision","departments","changes":[{"action","before?","after"}],"removed","total","rules","issues","needsConfirmation"}`.
  Actions: `create`, `transfer`, `update`, `suspend`, `restore`, `missing`.
  `needsConfirmation` is true when any member will be suspended or removed.
- `POST /organization/sync {"revision","rules","confirmOffboarding"}`:
  re-computes the plan and rejects a stale revision (409), validation issues
  (400), or offboarding without confirmation (400). Applies create/update and
  delete Human CRs. A failure marks the state `incomplete` with `pendingRules`
  and `syncNotice`; the next preview/sync retries cleanly.
- `GET /resources` -> `{"teams":[...],"workers":[{"name","published"}],"targets":{"<name>":"mcp|remote|managed"},"wecom":true,"syncIntervalSeconds":3600}`.
  `published` reflects `agentteams.io/worker-api-domain` on the Worker.

Mock directory (`AGENTTEAMS_WECOM_MOCK=1`): departments 总部(1) → 产品与研发(2) / 运营(3);
users `wecom-admin`(dept 1), `lin`(dept 2), `chen`(dept 3). Mock authorize
redirects immediately with `code=mock:<userId>` (defaults to the first user;
pass `&user=lin` to pick another). Users must be synced first before login.

## 2. MCP tool-level authorization

- `GET /mcp` -> `[{"server","worker","tools":["echo"],"revision":"..."}]`
  (revoked policies keep `tools: []`).
- `GET /mcp/{server}/tools` -> `["echo","write"]` discovered from the shared
  MCP registry document `mcp-servers/<server>.json` via JSON-RPC
  `tools/list` over Streamable HTTP (JSON or SSE response, bounded pagination).
- `PUT /mcp/{server}/{worker} {"revision","tools":[...]}` -> saves the grant.
  `tools: []` revokes. Unknown tools are rejected (400), stale `revision` is
  rejected (409). Responses are `{"server","worker","tools","revision"}`.

Inbound agent authentication is enforced by the shared Bearer token chain
(SA tokens, enterprise session tokens) plus Endpoint invocation keys for
external callers.

## 3. Sessions and autoscaling

- `GET /sessions` -> `[{"id":"<32 hex>","kind":"browser|api","displayName","userId","issued","expires"}]`.
- `DELETE /sessions/{id}` -> 204; revoking a browser session also revokes its
  derived API tokens.
- `POST /session/token` -> `{"token":"ates_...","expires":"RFC3339"}`; max
  30 minutes, bounded by the parent browser session lifetime.
- `GET /autoscale` -> `{"policy":{"enabled","minWorkers","maxWorkers","targetConcurrency","scaleIntervalSeconds"},"activeSessions","activeRequests","workers","desiredWorkers"}`.
  Semantics:
  - `activeSessions` is the live enterprise session count on this controller
    instance (browser sessions plus derived API tokens).
  - `activeRequests` is the live in-flight chat-completions count admitted by
    the endpoint concurrency gates on this controller instance.
  - `desiredWorkers` is the deterministic policy target:
    `clamp(ceil(load / targetConcurrency), minWorkers, maxWorkers)` when
    `enabled` and `load > 0`, otherwise `minWorkers`, where
    `load = max(activeSessions, activeRequests)`.
  - `workers` is the current replica count reported by the scaler adapter
    (`Service.Scaler`). With a Kubernetes client the cluster scaler counts
    the Worker custom resources in the controller namespace; without one
    (local embedded stack / tests) the deterministic local scaler reports
    `desiredWorkers` immediately (`workers == desiredWorkers`). Deployments
    can replace the adapter without changing the API contract.
- `PUT /autoscale` -> updates the policy (validation 400 on invalid ranges).
- `POST /autoscale/evaluate` -> returns the same computed status (re-evaluates
  `desiredWorkers` and queries the scaler for `workers`; no side effects).
  Sessions are held in controller memory (single-replica semantics, matching
  the Dashboard session store).

## 4. Cloud hosting and VPC

- `GET /cloud` -> `{"provider":"mock","region":"local","hosting":"managed","vpcs":[{"id","name","cidr","region","provider","status","createdAt"}]}`.
- `POST /cloud/vpcs {"name","cidr","region"}` -> 201 VPC record (defaults
  `cidr=10.0.0.0/8`, `region=local`; CIDR validated; duplicate name 409).
- `DELETE /cloud/vpcs/{id}` -> 204.
- `GET /cloud/vpcs/{id}/connectivity` -> `{"id","status","cidr","region","provider","latencyMs"}`.

The provider is an adapter boundary: local deployments use the mock provider;
a cloud VPC implementation can replace `Service` methods without changing the
API contract or persisted state.

## 5. Remote agents (keep original runtime)

- `GET /remote-agents` -> `[{"name","runtime","endpoint","vpcId","keepRuntime":true,"status","registeredAt"}]`
  (credentials are never returned).
- `POST /remote-agents {"name","runtime","endpoint","token","vpcId"}` -> 201.
  `name` matches `^[a-z0-9][a-z0-9-]{0,47}$`; `endpoint` must be http(s);
  `vpcId` must reference a registered VPC. Registers a `remote` deployment
  target visible in `/resources` and `/endpoints`.
- `DELETE /remote-agents/{name}` -> 204.

## 6. Custom image hosting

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

Write-only fields (`workerKey`, key hashes) are never returned.

- `GET /endpoints` -> administrators see all endpoints; other callers see only
  enabled endpoints whose `departments` include their primary department.
- `POST /endpoints/{name}` with `{action, revision, ...}`:
  - `stage`: `{version, worker?, workerKey?, target?, note?}` stages a new
    version (target must be a registered remote/managed target; worker must
    exist and have Worker API publication enabled). New endpoints start with
    `maxConcurrent=8`.
  - `publish`: `{version, revision}` requires the target to pass health
    preflight (a bounded-timeout probe of the target URL; unreachable hosts or
    5xx responses reject the publish with 400); sets `previous` to the prior
    active version and enables traffic.
  - `rollback`: `{revision}` republishes `previous`.
  - `disable`: `{revision}` stops new requests (keys are retained).
  - `worker-key`: `{version, workerKey, revision}` rotates the stored Worker key.
  - `access`: `{maxConcurrent, departments, revision}` (1..256; departments must exist).
  - `key-create`: `{label, expiresInDays, revision?}` -> `{"apiKey":"atk_...","revision"}`;
    returns the secret once.
  - `key-revoke`: `{keyId, revision?}` -> 204/200.
  All mutations are optimistic-concurrency checked against `revision` (409).
- `POST /endpoints/{name}/v1/chat/completions` (OpenAI chat-completions shape):
  accepts an endpoint invocation key (`atk_...`), an administrator, or a synced
  member whose primary department is granted. Requires `enabled`. Enforces
  `maxConcurrent` per controller instance (429 when full). Routes to the active
  version's Worker API endpoint (Bearer worker key) or to the deployment
  target's configured URL; targets without a URL answer a deterministic local
  mock response (`[mock] <endpoint> <version>: <last user message>`) for
  local development.

## Persistence and deployment notes

- Enterprise state is persisted as one JSON document at `enterprise/state.json`
  in object storage (`OSSStore`), using the same storage as the controller.
  When no object storage is configured (tests/local) an in-memory store is used.
- `OSSStore` uses optimistic concurrency: `Load` records the document's ETag
  (reading the body with an ETag-bound range GET so the body and version cannot
  tear), and `Save` writes with a conditional PUT — `If-Match` with the loaded
  ETag, or `If-None-Match` for the initial creation. A concurrent write from
  another controller replica makes the precondition fail, which is returned as
  HTTP 409 (`{"error":"企业状态已被并发修改，请刷新后重试"}`) without overwriting
  the newer state; the caller must reload and retry. If the storage backend
  reports no ETag (or rejects conditional writes), `Save` fails closed instead
  of silently falling back to an unconditional overwrite.
- Sessions, one-use tickets and login states live in controller memory and are
  invalidated on restart (re-login required), matching the Dashboard session model.
  Session revocation and `POST /logout` are transitive across chained API-token
  derivations; the Matrix proxy re-validates the Human binding on every request
  so offboarded members lose access immediately.
- Register the controller API under `/api/v1` at the gateway/reverse proxy; the
  Dashboard calls `/api/v1/enterprise/...` for login and `/api/v1/enterprise` via
  its authenticated proxy.

## Verification

```bash
cd agentteams-controller
go test ./internal/enterprise/
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./internal/enterprise/ ./internal/server/
```

`internal/enterprise` covers organization preview/sync/offboarding, WeCom login
and ticket exchange, session issuance/revocation, endpoint staging/publishing/
rollback/access/keys/chat invocation, MCP tool discovery/grants, cloud VPC,
remote agents, custom images and autoscale. `internal/server/enterprise_handler_test.go`
verifies route mounting, middleware RBAC and key-authenticated chat invocation.
