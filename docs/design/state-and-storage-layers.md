# State and storage layers

To plan a restore, identify what failed first. A Worker replacement can reuse
its mirrored files. A deployment restore also needs Controller resources,
Matrix history and any local files excluded from synchronization.

## Layers at a glance

| # | Layer | Where | Contents | Durability |
|---|---|---|---|---|
| L0 | Container scratch | container disk (`/tmp`, caches, `mc` alias files) | build caches, transient console state | Ephemeral |
| L1 | Agent homes | Worker home and Manager workspace | Only synchronized paths survive loss of the local volume |
| L2 | Object storage | One configured bucket with multiple prefixes | Shared files, task metadata, credentials, artifacts and delivery records |
| L3 | Controller resources | Embedded kine SQLite or the Kubernetes API | Resource specifications and status |
| L4 | Matrix | Homeserver storage | Room membership, timeline and event history |

## 1. Local disk and Agent homes

A Worker projects its configuration and mirrors files under
`agents/<name>/`. The exact exclusions depend on the Harness. For example,
Controller-managed credentials and local session data have different
recovery rules. Check [Harness recovery boundaries](harness-recovery-boundaries.md)
before reusing a local session or replacing a Worker.

The Manager uses `/root/manager-workspace`. In the local installation the
shared-file mirror does not back up this workspace. In `k8s` and `aliyun`
modes, the [Manager startup script](../../manager/scripts/init/start-manager-agent.sh)
pulls from the `manager/` prefix and pushes selected workspace files back.
The push excludes paths such as `.openclaw/` and `.cache/`. Preserve the
workspace volume for files outside the mirror.

## 2. Object storage: one bucket, in-bucket prefixes

The [Controller configuration](../../agentteams-controller/internal/config/config.go)
defaults `AGENTTEAMS_FS_BUCKET` to `agentteams-storage`. The provider may be
managed MinIO, OSS or a compatible S3 backend. The paths below are relative to
the bucket root. Use the complete bucket for migration, including prefixes
created by optional components.

| Prefix | Writer | Notes |
|---|---|---|
| `agents/<name>/…` | Controller projection and Worker home mirror | `runtime/runtime.yaml` is the member contract (`agentteams-controller/internal/service/runtime_config.go`) |
| `agents/<name>/credentials/matrix/password` | Controller | Controller-provisioned credential (`agentteams-controller/internal/service/deployer.go`) |
| `shared/tasks/<id>/…`, `shared/projects/…` | Task storage and read-only project history | `meta.json`, `spec.md`, `result.md`, workspace, reports (`plugins/teamharness/mcp/common/paths.py`) |
| `shared/knowledge/…` | Shared knowledge writers | TeamHarness resolves the read-only `global-shared/` alias using the configured global prefix (`plugins/teamharness/mcp/artifact/filesync.py`) |
| `teams/<team>/shared/{tasks,projects,knowledge}/…` | Controller and team members | Team-scoped metadata and files. The `projects/` prefix holds historical records. |
| `manager/…` | Manager | Selected files in Kubernetes and Aliyun modes (§1) |
| `agentteams-config/{workers,teams,humans}/…`, `agentteams-config/packages/…` | Controller | Resource manifests and package archives (`agentteams-controller/internal/config/config.go`; `agentteams-controller/internal/executor/package.go`) |
| `humans/<name>/files/…`, `.trash/`, `.uploads/`, `.control/…` | Controller human file API | `.control/` holds quota/trash/presign/lock state (`agentteams-controller/internal/server/human_files_handler.go`) |
| `control/coordination/{pending,completed}/…`, `control/task-native/…` | Controller | durable Matrix delivery queue and native-operation idempotency ledger (`agentteams-controller/internal/server/coordination_outbox.go`; `agentteams-controller/internal/server/task_native_operation.go`) |
| `quota/policies/<Kind>/<name>.json` | Controller quota API (`AGENTTEAMS_QUOTA_ENABLED=1`) | Per-subject quota policy document with `revision` revision guard and ETag conditional PUT; see `docs/design/quota.md`. |
| `quota/ledgers/<Kind>/<name>.json` | Controller quota engine | Per-subject usage ledger (window buckets + in-flight reservations) updated with ETag conditional writes; shared across controller replicas. |
| `quota/events/<YYYY-MM-DD>/<eventId>.json` | Controller / model gateway metering | Idempotent usage events (one object per event, If-None-Match create); source of `GET /api/v1/usage`. |
| `quota/lease-refs/<hash>.json` | Controller quota engine | Durable lease references so a Task/Worker lifecycle can release a reservation by id. |
| `enterprise/state.json` | Controller (enterprise API, opt-in) | Single enterprise state document (organization, policies, endpoints, cloud registries, autoscale policy) written with ETag conditional PUT (`agentteams-controller/internal/enterprise/store.go`). Temporary non-CRD model; see `docs/design/enterprise.md`. |
| `enterprise/secrets/<ref>.json` | Controller (enterprise API, opt-in) | Write-only Endpoint Worker invocation keys referenced by `enterprise/state.json` (`agentteams-controller/internal/enterprise/secrets.go`). |
| `im/state.json` | Controller (IM channels, opt-in) | Single IM channel configuration document (channels without credential values, room reply bindings) written with ETag conditional PUT (`agentteams-controller/internal/im/store.go`). See `docs/design/im-integration.md`. |
| `im/secrets/<ref>.json` | Controller (IM channels, opt-in) | Write-only channel credential maps referenced by `im/state.json` (`agentteams-controller/internal/im/store.go`). |

## 3. Controller resources

Enterprise API state (opt-in, `AGENTTEAMS_ENTERPRISE_ENABLED=1`) is stored in the object-storage prefix table above rather than in the kine database or CRDs. It is a single-document, ETag-conditional-write model with no schema watch/reconcile; include `enterprise/` in bucket backups and migrations, and see `docs/design/enterprise.md` for the migration plan.

The embedded Controller stores its [kine database](../../agentteams-controller/internal/store/kine.go)
at `<DataDir>/agentteams.db`. The default directory is
`/data/agentteams-controller`. In a Kubernetes deployment, the Kubernetes API
holds Worker, Manager, Team and Human resources. Files under
`agentteams-config/` provide declarative input. They do not capture all
live status or replace a database or cluster backup.

## 4. Recovery boundaries

| Failure | What to restore or check |
|---|---|
| Bucket loss | Restore the bucket, including task metadata, artifacts and delivery records from a consistent point. Verify references and pending work before restarting writers. |
| Enterprise state loss | When the enterprise API is enabled, restore `enterprise/state.json` **and** `enterprise/secrets/` together from the same bucket point; a state document with missing secret objects breaks Worker invocation key lookup. |
| Quota state loss | When `AGENTTEAMS_QUOTA_ENABLED=1`, restore the `quota/` prefix from the same bucket point. Losing ledgers resets counters (fail-open risk for hard limits until re-metered); policies can be re-applied through `PUT /api/v1/quotas/{subjectKind}/{name}` or re-imported. |
| IM channel state loss | When `AGENTTEAMS_IM_ENABLED=1`, restore `im/state.json` **and** `im/secrets/` together from the same bucket point (or re-seed from `AGENTTEAMS_IM_CONFIG` / `AGENTTEAMS_IM_CHANNELS`); missing secret objects leave channels unconfigured and callbacks fail closed. |
| Embedded volume loss | Restore the Controller database and any other services sharing that volume. Check the actual mounts before assuming MinIO or Matrix data survived. |
| Cluster resource loss | Recover resources and their backing secrets from the cluster backup. Verify identities against the object keys before reconciling. |
| Manager or Worker replacement | Restore local-only files from the corresponding volume, refresh credential bindings and check the mirrored workspace. |
| Matrix data loss | Restore the homeserver and verify membership and event history. Coordination receipts alone cannot reconstruct a room. |

When [switching object backends](storage-external-s3-backend.md), account for
writes on the target before switching back. A bucket rollback cannot roll back
Matrix events or Controller resource changes. See also
[Sessions and agent activity](session-and-agent-activity.md) for the difference
between conversation history and a reusable runtime session.
