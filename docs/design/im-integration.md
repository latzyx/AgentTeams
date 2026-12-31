# Configurable IM Channel Integration (WeCom / DingTalk / Feishu / WeChat Official Account)

Status: implemented opt-in capability behind `AGENTTEAMS_IM_ENABLED=1`
(default **off**). Text messages only. See [Limitations and honest status](#limitations-and-honest-status)
before enabling in production.

## 1. Scope and design goals

AgentTeams keeps Matrix as its single conversation bus. IM channels are an
edge adapter: external platform callbacks are verified, decrypted and
normalized into a unified `Message`, routed by configurable rules into an
**existing** AgentTeams Matrix room, and agent replies in that room are
relayed back to the originating IM chat.

Hard boundaries:

- **Pluggable adapter boundary.** Platform details live in
  `internal/im/adapters/<platform>` and register with `im.Register` from
  `init()`. Adding a platform requires no change to the service, HTTP handler
  or Matrix delivery code.
- **Configuration driven.** Channels, routes, whitelists, rate limits and
  credential references are configured through a file/env or the admin API.
  Every channel is created disabled unless `enabled: true` is set; the whole
  surface requires `AGENTTEAMS_IM_ENABLED=1`.
- **No second identity system.** Inbound messages are injected into Matrix as
  an existing `Human` CR's Matrix account (via its identity source). Sender
  mapping reuses `Human.spec.identitySource` (`issuer` + `subject`) or an
  explicit `route.target.human`. Replies are relayed from the bound room by
  the existing Matrix AppService transaction path. No IM shadow users or
  parallel sessions are created.
- **Honest boundaries.** Mock mode is explicit and refused by default;
  health checks report "configuration valid" without pretending to probe the
  vendor API; unsupported transports are documented rather than faked.

## 2. Package layout

```
internal/im/
├── types.go            Unified Message, ChannelConfig/View, Route, Outbound*, Deliverer
├── registry.go         Connector interface, Register/Lookup/Platforms
├── config.go           Env loading + startup channel seeds (file / inline JSON)
├── store.go            im/state.json (ETag conditional writes) + im/secrets/ SecretStore
├── service.go          Channel CRUD, callback processing, routing, dedup, rate limit,
│                       bindings, Matrix reply relay, outbound retries
├── dedup.go            Bounded TTL replay cache + fixed-window rate limiter
├── handler.go          /api/v1/im admin API + public webhook handler
├── imcrypto/           SHA1/SHA256 signatures, AES-256-CBC + PKCS7, WeCom/Feishu payload crypto
└── adapters/
    ├── wecom/          企业微信自建应用回调 + 群机器人 webhook
    ├── dingtalk/       钉钉 outgoing 机器人回调 + 加签 webhook 发送（Stream 模式未实现）
    ├── feishu/         飞书/Lark 事件订阅回调 + 开放平台消息发送
    ├── wechatofficial/ 微信公众号签名/加密回调 + 客服消息发送
    ├── mock/           显式本地模拟平台（仅 AGENTTEAMS_IM_MOCK=1）
    └── all/            blank imports, wiring site (imported by internal/server/http.go)
```

### Connector contract (`internal/im/registry.go`)

```go
type Connector interface {
    Platform() string
    ValidateConfig(cfg *ChannelConfig) error
    HandleCallback(ctx context.Context, cfg *ChannelConfig, req CallbackRequest) (*CallbackResult, error)
    Send(ctx context.Context, cfg *ChannelConfig, target OutboundTarget, msg OutboundMessage) (SendResult, error)
    Health(ctx context.Context, cfg *ChannelConfig) HealthStatus
}
```

- `HandleCallback` verifies signature/timestamp, decrypts, decodes, and
  returns the exact HTTP body the platform expects (URL verification echo,
  challenge JSON, `success`, empty 200) plus normalized `Messages`.
- `Send` performs one platform delivery attempt. The service owns bounded
  retries.
- `ChannelConfig` is passed with credentials filled in memory; the persisted
  state never contains credential values (only `credentialFields` names).
- `LongConnector` is an optional extension (`Start(ctx, cfg, sink)`) reserved
  for platforms whose receive path is a persistent connection. No built-in
  adapter implements it today.

## 3. Supported platforms and credential keys

Common fields for all platforms (in the `ChannelConfig` JSON):

| Field | Meaning |
|---|---|
| `id` | Channel ID, `^[a-z0-9][a-z0-9_-]{0,63}$`, used in callback URL and secret key |
| `platform` | Registered adapter key (`wecom`, `dingtalk`, `feishu`, `wechat_official`, `mock`) |
| `name` | Display name |
| `enabled` | Must be `true` to accept callbacks or outbound sends (default `false`) |
| `options` | Non-secret platform options (e.g. `apiBase`, WeCom `sendMode`) |
| `credentials` | Write-only secret map; never returned by the API or persisted in state |
| `routes` | Ordered routing rules (see §5) |
| `whitelist` | Optional `senderIds` / `chatIds` allowlists (both must match when both set) |
| `rateLimitPerMinute` | Per-channel inbound limit; default `60`, `0` disables |

### 3.1 企业微信 `wecom`

Inbound: self-built app receive callback (`GET` URL verification, `POST`
encrypted XML). Outbound: app message API (`message/send`) or group chat API
(`appchat/send` when `target.kind == "chat"`), or a group-robot webhook when
`webhookUrl` is configured and `target.kind == "robot"` / `options.sendMode == "webhook"`.

| Credential key | Required | Notes |
|---|---|---|
| `corpId` | yes | Corporate ID; also verified as decrypted `receiveid` |
| `token` | yes | Callback token |
| `encodingAesKey` | yes | 43-char EncodingAESKey |
| `agentId` + `secret` | one send path | Self-built app ID (numeric) and secret |
| `webhookUrl` | alternate send path | Group robot webhook URL |

Options: `apiBase` (default `https://qyapi.weixin.qq.com`), `sendMode: "webhook"`.

Callback verification flow:
1. `GET ?msg_signature&timestamp&nonce&echostr`: compute
   `sha1(sort(token, timestamp, nonce, echostr))`; decrypt `echostr` with
   AES-256-CBC (`key = Base64Decode(EncodingAESKey + "=")`, `IV = key[:16]`);
   verify `receiveid == corpId`; echo the decrypted message.
2. `POST`: read `<Encrypt>` from XML; verify
   `sha1(sort(token, timestamp, nonce, Encrypt))`; decrypt
   (`16 random + 4-byte big-endian length + message + receiveid`), verify
   `corpId`, parse inner XML, emit text messages (`MsgId`, `FromUserName`,
   `Content`, optional `ChatId`). Reply `200` with an empty body.

### 3.2 钉钉 `dingtalk`

Inbound: outgoing robot callback URL. Outbound: signed custom-robot webhook.
DingTalk Stream (WebSocket) mode is **not** implemented; use outgoing robot
webhooks. Signature covers headers `timestamp` (milliseconds) and `sign`:
`Base64(HMAC-SHA256(secret, timestamp + "\n" + secret))`, with a ±1 hour
timestamp window. Sending appends `timestamp` and `sign` to the webhook URL
(the same signing formula, current millisecond timestamp) and posts
`{"msgtype":"text","text":{"content":"..."}}`.

| Credential key | Required | Notes |
|---|---|---|
| `secret` | yes | Robot signing secret |
| `webhookUrl` | yes | Custom robot webhook URL (may contain `access_token`) |

Decoded text messages use `msgId`, `senderId`, `senderNick`,
`conversationId`, `conversationType` (`1`/`2` → single/group), `text.content`
and `atUsers`.

### 3.3 飞书 / Lark `feishu`

Inbound: event subscription callback (`im.message.receive_v1`, URL
verification challenge). Outbound: open-platform IM message send with
`tenant_access_token` (cached until expiry minus 1 minute).

| Credential key | Required | Notes |
|---|---|---|
| `appId` | yes | App ID |
| `appSecret` | yes | App secret (token + send) |
| `verificationToken` | yes | Must match `challenge.token` / `header.token` |
| `encryptKey` | optional | When set, enables `X-Lark-Signature` verification and encrypted events |

Options: `apiBase` (default `https://open.feishu.cn`; Lark global use
`https://open.larksuite.com`).

Verification flow:
- With `encryptKey`: require `X-Lark-Request-Timestamp`,
  `X-Lark-Request-Nonce`, `X-Lark-Signature`; expected signature is hex
  `SHA256(timestamp + nonce + encryptKey + rawBody)`.
- If the body is `{"encrypt":"..."}`: decrypt with AES-256-CBC
  (`key = SHA256(encryptKey)`, `IV = key[:16]`), plaintext
  `16 random + 4-byte length + JSON`; reject when `encryptKey` is not set.
- Challenge: verify `token == verificationToken` and return
  `{"challenge":"..."}`.
- Event: verify `header.token == verificationToken`; accept
  `im.message.receive_v1` from human senders only; parse `message.content`
  JSON (`{"text":"..."}`). `chat_type` `p2p` → single, otherwise group.

Send chooses `receive_id_type` from `target.kind`: `chat`/`chat_id`/empty →
`chat_id`, `open_id`/`user` → `open_id`, plus `user_id`, `union_id`.

### 3.4 微信公众号 / 微信客服 `wechat_official`

Inbound: Official Account message callback (plaintext or safe/encrypted XML).
Outbound: customer-service text message (`/cgi-bin/message/custom/send`).
Personal WeChat (个人微信) has **no official individual API** and is not
supported; no unofficial hooks/protocols are used.

| Credential key | Required | Notes |
|---|---|---|
| `appId` | yes | Official Account AppID; also checked as decrypted `receiveid` |
| `appSecret` | yes | AppSecret for access token |
| `token` | yes | Callback token |
| `encodingAesKey` | required for safe mode | 43-char key; omit for plaintext-only mode |

Options: `apiBase` (default `https://api.weixin.qq.com`).

Verification flow:
- `GET ?signature&timestamp&nonce&echostr`: verify
  `sha1(sort(token, timestamp, nonce))`, echo `echostr`.
- `POST` encrypted XML (`<Encrypt>`): verify
  `msg_signature = sha1(sort(token, timestamp, nonce, Encrypt))`; decrypt
  `16 random + 4 len + XML + receiveid`; verify `receiveid == appId`; parse
  inner XML (`MsgId`, `FromUserName` as openid, `Content`).
- `POST` plaintext: verify `signature = sha1(sort(token, timestamp, nonce))`.
- Always acknowledge with `200` body `success` unless the text message was
  handled by passive reply (this implementation routes asynchronously and
  sends via customer-service API).

Customer-service replies are subject to WeChat's 48-hour interaction window.

### 3.5 `mock`

Local development/test adapter with no network calls. Callback `GET` returns
`mock-ok`; `POST` accepts a JSON message (`messageId`, `senderId`,
`chatId`, `chatType`, `text`, `timestamp`) or `{"messages":[...]}`. Optional
credential `token` can require `?token=` or `X-Mock-Token` on callbacks; sends
are recorded in memory. Rejected unless `AGENTTEAMS_IM_MOCK=1` is set; never
enable in production.

## 4. Configuration

| Env | Default | Meaning |
|---|---|---|
| `AGENTTEAMS_IM_ENABLED` | `false` | Build the IM service and mount `/api/v1/im/*` routes |
| `AGENTTEAMS_IM_MOCK` | `false` | Allow the explicit `mock` platform (dev/tests only) |
| `AGENTTEAMS_IM_CONFIG` | — | Path to a JSON channel config file |
| `AGENTTEAMS_IM_CHANNELS` | — | Inline JSON channel config (same schema) |
| `AGENTTEAMS_IM_CALLBACK_BASE` | — | External base URL reported to the UI (e.g. `https://agents.example.com`) |
| `AGENTTEAMS_IM_SEND_RETRIES` | `3` | Total outbound attempts (programmatic `Config.SendRetries`) |

Config document:

```json
{
  "channels": [
    {
      "id": "wecom-support",
      "platform": "wecom",
      "name": "企业微信客服",
      "enabled": true,
      "options": { "apiBase": "https://qyapi.weixin.qq.com" },
      "credentials": {
        "corpId": "ww...",
        "agentId": "1000002",
        "secret": "...",
        "token": "...",
        "encodingAesKey": "..."
      },
      "routes": [
        { "name": "vip", "match": { "senderIds": ["zhangsan"] },
          "target": { "kind": "team", "name": "support", "human": "lin" } },
        { "name": "default", "match": { "default": true },
          "target": { "kind": "worker", "name": "support-bot" } }
      ],
      "whitelist": { "senderIds": [], "chatIds": [] },
      "rateLimitPerMinute": 60
    }
  ]
}
```

- Startup seeds from file/env are validated as a whole and **upserted** over
  persisted state with the same channel ID. Runtime admin changes are stored
  in `im/state.json`; channels created only through the admin API survive
  restarts. Invalid seed configuration fails controller startup when IM is
  enabled.
- Credentials are stored per channel in `im/secrets/channel-<id>.json` (OSS)
  or an in-memory store when object storage is unavailable. The state document
  stores only `credentialFields` (names). On startup, credentials come from
  the config file/env; admin edits go to the secret store.

## 5. Routing and message flow

1. Platform sends `GET/POST /api/v1/im/webhook/{id}` (public; authenticated by
   the connector's signature verification). Unknown or disabled channels
   return `404`.
2. Connector verifies and normalizes messages (text only; other message types
   are acknowledged and ignored).
3. **Whitelist**: if `senderIds` is non-empty the sender must be listed; if
   `chatIds` is non-empty the chat must be listed; both checks apply.
4. **Route match** (first match wins): a route matches when all non-empty
   criteria match: `senderIds`, `chatIds`, `prefixes` (case-insensitive text
   prefix). `default: true` or an empty match is a catch-all.
5. **Rate limit**: fixed one-minute window per channel
   (`rateLimitPerMinute`, default 60). Over-limit messages are dropped and
   logged (callback still succeeds to stop platform retries).
6. **Dedup + singleflight**: key is `(channel, messageId)`. Duplicate callback
   deliveries are processed once; concurrent duplicates share one delivery.
   A failed delivery is **not** marked seen, so a platform retry is processed.
   TTL 1 hour, capacity 8192 entries.
7. **Delivery** (`im.Deliverer`, production implementation
   `MatrixDeliverer` in `internal/server/im_delivery.go`):
   - `room` → target Matrix room ID.
   - `team` → `Team.status.teamRoomID` (or `leaderDMRoomID` when
     `target.room == "leader-dm"`).
   - `worker` → `Worker.status.roomID`.
   - Sender identity: `target.human` names an existing Human CR; otherwise the
     deliverer finds the unique Human whose `spec.identitySource.subject ==
     senderId` and whose issuer matches the platform aliases (`wecom`,
     `dingtalk`, `feishu`/`lark`, `wechat_official`/`wechat`). No match → 403;
     ambiguous → 409. The message is sent with that Human's Matrix token after
     joining the room, so the existing Matrix wake / Human auth / audit paths
     apply unchanged.
   - The delivery is recorded in `im/state.json` as a `RoomBinding` (capped at
     4096, oldest evicted).
8. **Reply relay**: when the Matrix AppService push receives a room message
   from any sender other than the bound Human identity (excluding
   progress/coordination/control/edit events), `Service.RelayFromMatrix`
   sends the text back to the bound IM chat (group → `chatId`, single →
   `senderId`) with bounded retries and relay dedup by Matrix event ID.
9. **Explicit outbound**: `POST /api/v1/im/messages` sends a text notification
   to a specified channel target without requiring a room binding.

Concurrency and persistence: state writes are serialized in-process
(`stateMu`) and guarded by ETag conditional PUT (`im/state.json` returns 409
on conflict). Outbound sends retry up to 3 attempts with exponential backoff
(200 ms, 400 ms) on network errors and 5xx/429; explicit 4xx errors are not
retried. HTTP calls to platform APIs use a 10 s timeout; token caches refresh
before expiry.

Audit: channel create/update/delete (`im_channel_update`,
`im_channel_delete`) and message delivery summaries (`im_message_inbound`,
`im_message_outbound`) are appended to the existing audit trail via
`internal/audit`. Events never include message text or credential values.

## 6. HTTP API contract (for the frontend configuration page)

All admin routes require the controller authentication middleware and an
administrator caller (`RoleAdmin` or Human `permissionLevel == 1`). Errors are
`{"error":"<message>"}` with status 400/401/403/404/409/429/502/503.

| Method & path | Auth | Purpose |
|---|---|---|
| `GET /api/v1/im/options` | public | Feature probe: `{enabled, mock, platforms, callbackBase}`. `mock` platform is hidden unless `mock` is true. |
| `GET /api/v1/im/channels` | admin | `{"channels":[ChannelView...]}` |
| `GET /api/v1/im/channels/{id}` | admin | One `ChannelView` |
| `PUT /api/v1/im/channels/{id}` | admin | Create/update channel; returns `ChannelView` |
| `DELETE /api/v1/im/channels/{id}` | admin | Delete channel and clear credentials; `{"ok":true}` |
| `GET /api/v1/im/channels/{id}/health` | admin | `HealthStatus` (`ok`, `platform`, `configured`, `enabled`, `message`, `checkedAt`) |
| `POST /api/v1/im/messages` | admin | Outbound send: `{"channelId","target":{"id","kind"},"text","replyTo"}` → `{"ok":true,"messageId"}` |
| `GET /api/v1/im/webhook/{id}` | public | Platform URL verification callback |
| `POST /api/v1/im/webhook/{id}` | public | Platform message/event callback |

`ChannelView`:

```json
{
  "id": "wecom-support",
  "platform": "wecom",
  "name": "企业微信客服",
  "enabled": true,
  "options": { "apiBase": "https://qyapi.weixin.qq.com" },
  "credentialFields": ["corpId", "secret", "token", "encodingAesKey"],
  "credentialsSet": { "corpId": true, "secret": true, "token": true, "encodingAesKey": true },
  "routes": [ ... ],
  "whitelist": { "senderIds": [], "chatIds": [] },
  "rateLimitPerMinute": 60,
  "callbackPath": "/api/v1/im/webhook/wecom-support",
  "createdAt": "2026-12-31T00:00:00Z",
  "updatedAt": "2026-12-31T00:00:00Z"
}
```

Credential write semantics on `PUT`:
- Omitted `credentials` map: keep existing values.
- New/changed value: replace.
- Empty string: clear that field.
- `"***"`: keep existing value (safe round-trip of a redacted form).
- Values are **never** returned by any API; show `credentialFields` /
  `credentialsSet` and an input placeholder "已配置，留空保持不变".

`PUT` request body is a full channel config (`platform`, `name`,
`options`, `routes`, `whitelist`, `rateLimitPerMinute`, optional `enabled`;
omitted `enabled` keeps the existing value, default `false` on create).
`platform` is immutable once the channel exists (409). Channel IDs and
platform configs are validated by the adapter's `ValidateConfig`.

Callback URL shown to platform operators: `AGENTTEAMS_IM_CALLBACK_BASE +
callbackPath` (or the current dashboard/controller origin + `callbackPath`).

## 7. Limitations and honest status

- **Personal WeChat (个人微信)**: no official API; intentionally unsupported.
- **WeChat Official Account**: text customer-service replies are limited to
  WeChat's 48-hour interaction window; template/subscription messages, media,
  menus and articles are not implemented.
- **DingTalk Stream mode**: not implemented (no WebSocket long connection).
  The outgoing robot callback + signed webhook send path is implemented. The
  `im.LongConnector` interface reserves an extension point.
- **WeCom**: self-built app callback and group-robot webhook are implemented;
  group chat/appchat send is supported via `target.kind == "chat"`; wecom
  "客服" / external contact APIs and media messages are not.
- **Feishu**: event subscription callback only (no long-connection mode);
  only `im.message.receive_v1` text messages are handled.
- **Text only**: image/file/voice/card/interactive messages are acknowledged
  and ignored by all adapters.
- **Identity mapping**: the sender must correspond to an existing synced
  Human (`spec.identitySource`) or an explicitly configured `target.human`;
  this design never auto-creates Humans or second identities. For WeCom,
  Organization Sync already creates Humans with `issuer: "wecom"` and
  `subject: <userId>`, so synced users map automatically when
  `route.target.human` is omitted.
- **Reply relay requires Matrix AppService push** (`AGENTTEAMS_MATRIX_APPSERVICE_ENABLED`
  with transactions delivered to the controller). Without it, inbound
  routing works but agent replies in rooms are not relayed back to IM.
- **Single replica / in-memory protection**: dedup cache, singleflight and
  rate limiter are in-process. Multiple controller replicas each keep their
  own caches and limit windows; state persistence uses ETag conditional
  writes and surfaces 409 conflicts, not distributed locks.
- **Health checks** validate local configuration and adapter prerequisites
  only; they do not perform a live vendor API call (no credential spend).
- **Mock mode** (`AGENTTEAMS_IM_MOCK=1`) is for local development/tests only;
  it is not a production fallback and is never auto-enabled.
- **Bindings**: persisted in `im/state.json` (capped at 4096); replies are
  relayed to every bound chat for a room. Deleting a channel stops relays for
  that channel; stale bindings remain harmless and are evicted by the cap.

## 8. Testing

All platform adapters are tested offline with locally generated keys and
`httptest` fake vendor endpoints; no real credentials or network access are
required:

- `internal/im/imcrypto/crypto_test.go`: WeCom/WeChat AES payload round-trip,
  SHA1 signature sorting, Feishu encrypt/signature, padding rejection.
- `internal/im/adapters/wecom/wecom_test.go`: URL verify, encrypted XML
  decode, app/chat send, webhook send, invalid signature.
- `internal/im/adapters/dingtalk/dingtalk_test.go`: callback signature and
  timestamp window, event decode, signed webhook send.
- `internal/im/adapters/feishu/feishu_test.go`: encrypted challenge,
  signature/token rejection, message event decode, tenant token send.
- `internal/im/adapters/wechatofficial/wechatofficial_test.go`: URL verify,
  encrypted and plaintext message decode, customer-service send.
- `internal/im/service_test.go`: seed/masking/credential semantics, mock
  gate, routing/dedup/bindings/relay, whitelist/prefix/rate limit, delivery
  failure retry, outbound retry classification, concurrent duplicate
  callbacks, validation errors.
- `internal/im/handler_test.go`: admin RBAC, CRUD, redaction, webhook
  handling, trailing-JSON rejection.
- `internal/server/im_handler_test.go`: feature-flag route mounting, admin
  API through auth middleware, public webhook/outbound, Matrix deliverer
  room/Human resolution, AppService reply hook.

Run (Windows packages that do not import `internal/server/avatars.go`):

```bash
cd agentteams-controller
go test ./internal/im/...
```

For `internal/server` on Windows, cross-compile the test binary and run it in
WSL:

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o ../.tmp-test/server.test ./internal/server/
wsl -e bash -lc "cd /mnt/e/code/AgentTeams/.tmp-test && chmod +x server.test && ./server.test -test.run 'TestIM|TestMatrixDeliverer|TestAppserviceRoomMessageRelayHook'"
```
