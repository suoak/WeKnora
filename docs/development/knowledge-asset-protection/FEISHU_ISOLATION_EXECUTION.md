# Fresh acceptance database: reviewed execution boundary

Status: preparation only. No database, directory, Redis namespace or replacement
container has been created by this task. Model identity: UNKNOWN. This document
implements the owner's chosen path 1 from `FEISHU_ACCEPTANCE_ISOLATION.md`.
The later owner instruction supersedes that plan's optional historical control
handoff: **do not import epochs, receipts, system_service, recovery_required,
control_audit, old queue/task state, grants or personal OAuth credentials**.
The retained failed Wiki A fixture stays unchanged in the old database. Repeat
an equivalent A+B lifecycle using NEW normal API fixtures after isolation.

## Helper and phase meanings

`scripts/ops/knowledge_asset_isolated_acceptance.py` is a read-only inspector and
validator, not a deployer. Its remote operations are Docker inspect/image inspect,
Docker copy **to stdout** of official migration source, known-file hashes/tool
version, read-only PostgreSQL transactions, Redis AUTH/SELECT/DBSIZE/CLIENT LIST,
resource metadata and MySQL MainPID reads. It never starts/stops containers,
creates host paths/databases, copies SQL rows or mutates Redis. The current
DPAPI acceptance state is read-only; manifests and receipts are unique files in
an existing outside-repository directory. No plaintext credentials are written.

Use full exact old and target SHAs; do not treat the example target as a standing
authorization for a newer candidate. Root verifies actual CI/native/build and
independent review before executing writes. Image staging PASS is not that review.

```powershell
python scripts/ops/knowledge_asset_isolated_acceptance.py inspect `
  --source-sha <full-current-old-SHA> --target-sha <full-validated-target-SHA> `
  --stage-attempt <authoritative-attempt> --output-dir E:/AIData/Codex/tmp
```

The resulting public JSON contains the private manifest filename and its
canonical plaintext SHA256; the manifest itself is CurrentUser-DPAPI encrypted.
It binds the original containers/configuration/mounts, database identity, schema
metadata, selected rows and their hashes, approved target image IDs, application
binary and official migration hashes. Exact configuration and authentication
records remain encrypted. A missing/incomplete target stage yields PARTIAL, not
cutover readiness. Regenerate the manifest after final staging. Manifests expire
after one hour of database server time; changed source rows, configuration or
staging require a new inspect, never modification of the old manifest.

Subsequent commands additionally require `--manifest <file.dpapi>`,
`--manifest-sha256 <public-digest>`, and `--lease-pid <root-lease-holder-PID>`.
They independently inspect live state; no supplied PASS receipt substitutes for
the database/schema/rights/expiry/configuration/mount/Redis checks. The validator
checks the original `.resource-execution.lock` in `/proc/locks` without writing
its PID file or claiming ownership of root's lease.

| Phase | Root's preceding manual action | Required observed state |
| --- | --- | --- |
| `inspect` | None | Original runtime/config; prospective DB/three directories absent; Redis candidate has zero keys, clients and configured consumers |
| `validate-prepare` | Create/migrate fresh DB, copy only reviewed bootstrap rows, create three empty directories | Original sole APP still running, target containers absent, new DB and whitelist independently match, business/source/task/OAuth tables empty |
| `validate-cutover` | Stop original APP/worker, Frontend and DocReader; retain them with restart policy `no` | All original components stopped, no replacement containers or unknown partial state, Redis candidate still unused, new paths still empty |
| `verify` | Create/start exactly the three pinned target components | Original components stay stopped; exact new images/running APP binary, permitted ENV/host/network/mount deltas, fresh DB/current roles/expiry/config equality; still no acceptance business fixtures |

All mutation phases and runtime validation are NOT_RUN here. A PASS is scoped to
that read-only phase, never overall P0 approval or Feishu/provider acceptance.
Any failure/partial/unknown outcome stops progression. Never automatically retry
a creation, migration, copy or start. Inspect the retained evidence; do not clear
or overwrite a conflicting database/path/container/queue to make a retry pass.

## Concrete source-backed namespace manifest

The sole PG container is `knowhub-feishu-v2-d6e99d894d3a-postgres-1`; retain it.
Original DB is exactly `feishu_reliability_main_retry1_20261211`. Allocate the
manifest's unique `asset_acceptance_<32-hex-run-id>` database using template0;
check absence under the execution lease immediately before creation, refusing
overwrite. Preserve PG server, user/password, driver, security and extensions.
The private manifest also pins the existing database owner, encoding, collation,
ctype, database ACL and connection policy. Root must create the new database
with those same existing-role/locale properties; the validator independently
compares them and permits only the database-name difference, never new roles or
broader privileges. Unexpected nondefault ACL requirements need root review.

The dedicated Redis is `knowhub-feishu-single-redis-20261211`. DB1 was an UNUSED
candidate at the read-only capture; it is not reserved. Existing configured APP
DBs were 0 and 15. Root must hold the original execution lease through final
zero-DBSIZE/no-client/no-configured-consumer recheck and target start. On collision,
stop. Do not auto-select another DB, FLUSH, DEL, RESTORE or copy keys. Keep existing
REDIS_PREFIX and WEKNORA_REDIS_NAMESPACE bytes unchanged. Old key-count changes
can reflect expiry or prior consumer activity: counts alone do not prove task
preservation, and the helper never reads task payloads or old control values.

One new run root under the verified ordinary-user-owned PARENT is:

`/mnt/sata0/knowhub-feishu-v2-builds/upstream-v091-20261202/asset-acceptance-<run-id>/`

Create only `files`, `feishu-staging`, `docreader` below it, owner UID1000,
private permissions compatible with the unchanged container users. Reject every
symlink/parent resolution/ownership drift and existing nonempty path. Keep old
directories intact. Bind exact old/new source paths from the sealed manifest:

| Component | Existing destination | New source below run root |
| --- | --- | --- |
| APP | `/data/files` | `files` |
| APP | `/data/feishu-staging` | `feishu-staging` |
| APP | `/tmp/docreader` | `docreader` |
| DocReader | `/tmp/docreader` | the same NEW `docreader` |

The two old `/tmp/docreader` bind sources are actually different; do not infer
they were previously shared. Root explicitly authorized the new shared cache.
Preserve destinations, access modes, provider and all other host/security/resource
settings. APP config YAML and builtin model YAML stay on their original bind
sources and must remain byte-identical; no old file/cache directory is mounted.
No old native handles survive a stopped old process and a separately created APP.

Source trace for downstream isolation (same source paths in current and candidate):

- `internal/container/container.go:initDatabase` constructs the common GORM and
  migration connections from DB_HOST/PORT/USER/PASSWORD/**DB_NAME**.
- `initRetrieveEngineRegistry` registers postgres keyword/vector retrieval using
  that SAME GORM DB; `engine_factory.go:createPostgresEngine` uses that DB for
  `UseDefaultConnection`, and rejects custom PG connections. Current tenant's
  retriever overrides are empty and enabled RETRIEVE_DRIVER is postgres only.
- No PGVECTOR_DSN or other independent namespace-bearing DSN was present in the
  observed APP ENV. Neo4j is not enabled. The helper fails closed on independent
  DSNs, graph enablement, non-postgres drivers or tenant retriever overrides;
  root must review any namespace-only delta preserving server/credentials before
  execution. Never disable a feature to satisfy this guard.
- `container.go:initRedisClient`, `router/task.go:getAsynqRedisClientOpt` and
  `container/feishu_sync_control.go:startFeishuSyncControl` share the configured
  **REDIS_DB** for client/task/control state; there is no historical control import.
- The mounted Go MCP server is part of the APP binary (`internal/router/router.go`
  imports `internal/mcpserver`); its executable source identity is the APP's.
  Frontend and DocReader use the exact source-pinned staged images. DocReader has
  no independent DB/Redis store ENV in the observed configuration.

The only intended differences are source upgrade to the reviewed target images,
KNOWHUB_SOURCE_SHA/FEISHU_SYNC_SOURCE_SHA, APP DB_NAME/REDIS_DB, the four bind
instances above, and Frontend APP_HOST routing to the new APP name. Retain the
existing network IDs/static aliases and add the manifest's new component names;
stopped old components must not concurrently serve aliases. No provider/model/
API/OAuth/callback/security values change. FEISHU_SYNC_WORKER_ID and
FEISHU_SYNC_EXPECTED_WORKERS remain empty: automatic mode derives the actual
new container host:PID identity. Do not substitute a source SHA for a worker ID.

## Official migration, minimal SQL bootstrap and stop-before-start

Root holds `upstream_v091_resource_guard.acquire_execution_lease(PARENT)` and
the unchanged `require_admission('start', 8 GiB disk, 10 GiB peak)` through the
reviewed operation. Preserve MySQL MainPID1518 and unrelated QA. No second APP
or service worker is started. A migration-only process does not start APP workers.

The running image contains `/usr/local/bin/migrate`; observed version is **dev**,
SHA256 `86e27d50ccac59a86381e5e8a52c901c82f33df177bfd654e815d86c73bc9952`.
The sealed manifest records this identity plus every official `.up.sql` digest
(167 files at capture, latest3072) and the source image identity. Root must pin
the target image's migration executable/source before running it, not use an
unrelated downloaded CLI. No tool was installed or migration executed here.

`cmd/schema-upgrade` is the official migration-only Go entry point, but currently
requires `--from>0` and an existing `schema_migrations` row; it cannot directly
bootstrap an empty DB. On a clean earlier version its exact invocation is
`schema-upgrade --from <observed-clean-version> --to 3072`, working directory
`/app` with the target's unchanged DB connection values except new DB_NAME.
It reads KNOWHUB_MIGRATION_DSN/DB_* from the process environment. Never seed a
fake version, force a version, enable dirty recovery or suppress guards to use it.

For a fresh database, use the already installed migration CLI in a **migration-only
target-image process**, overriding APP entrypoint, working directory `/app`:

```text
/usr/local/bin/migrate -path /app/migrations/versioned \
  -database <same-server-URL-with-NEW-database-and-no-password> up
```

Root supplies the existing user/password through the private child-process
PGUSER/PGPASSWORD environment (lib/pq supports those), retaining connection
security. Never put passwords in CLI arguments, output, host files or public
receipts. Do not pass `force`, `down`, dirty recovery or skip migrations. Retain
the stopped migration process and private error evidence on failure; do not start
APP. Verify clean Schema3072 plus exact columns/constraints/indexes/enabled
triggers/functions/extensions against the sealed metadata. Any fresh-vs-old
schema discrepancy is BLOCKED for source review, not a reason to drop protections.

After official migration, copy only these selected rows/columns, through private
in-memory streams and ONE destination transaction, with source read-only snapshot
and digest recheck under the lease. Do not dump/restore old business data:

| Table | Exact selector and columns |
| --- | --- |
| tenants | ID10031; `TENANT_COLUMNS` in helper; no old storage backend pointer, storage-used counter, API grants or credential blobs |
| users | exactly the existing authorized session's user UUID; `USER_COLUMNS`; preserve active/admin/cross-tenant flags and password hash exactly, no second user |
| tenant_members | only that user +10031, current nondeleted membership; preserve exact role/status/IDs/timestamps, no other memberships |
| auth_tokens | only that user's current server-issued access row selected by exact token digest; preserve token/session/expiry/revocation, no refresh/history/minting |
| source_id_sessions / external_identities | only exact current external-session linkage if present; no inferred employee or subject identity |
| models | active/nondeleted tenant10031 models and active builtin tenant10000 models, bounded64; exact `MODEL_COLUMNS` including parameters/default/source/managed_by/IDs |
| system_settings | exactly integration.feishu.personal_app and six model.default.*_id keys; exact `SETTING_COLUMNS`, encrypted enterprise app value unchanged |

At capture this is 1 tenant, 1 user, 1 membership, 1 access row, 4 models,
7 settings, 0 SourceID/external rows. Actual selectors/rows are private. A local
SourceID session requires a separate exact current policy/link/FK review and is
deliberately BLOCKED; do not omit it or copy all identity history as a workaround.
Current role, employee binding and expiry must not be changed or extended. If
the current access expires, root performs ordinary authorized login then re-inspects;
the helper does not refresh or write shared acceptance state.

Use the helper's selected columns literally: e.g. `INSERT INTO tenants(<columns>)
SELECT <columns> FROM jsonb_populate_record(NULL::tenants, <private-JSON>)`.
For natural-key settings omit only the surrogate ID to avoid collision with
fresh migration seeds; configuration/audit fields in the whitelist still match
exactly. Copy each selected row once, abort on conflict or changed source hash;
do not use blanket ON CONFLICT UPDATE. Preserve all FK constraints and enabled
triggers during import. `pg_get_constraintdef` metadata in the encrypted manifest
is the live FK review input: users/tenant-members/selected sessions must be loaded
in parent-first order. Models' builtin tenant10000 is not a reason to copy other
tenant/user rows; the current schema has no models.tenant_id FK. Unexpected
dependencies are BLOCKED for root review, never synthesized.

The actual read-only FK capture confirms `users.tenant_id -> tenants.id`,
`auth_tokens.user_id -> users.id`, and the selected external/session user FKs;
no FK was present for models.tenant_id or tenant_members in that capture.
This does not replace destination FK comparison after the official migrations.

Advance only destination sequences for inserted surrogate IDs to their actual
new-table MAX under the same transaction; never copy old sequence state or old
control receipts. The fresh official usage analytics rollout marker is generated
by migrations3046/3047 and is NOT copied from the old DB.

Before APP startup, source/business/resource/queue/outbox/private OAuth tables,
old lifecycle/hold ledgers, storage backend bindings and vector-store overrides
must be empty. No original KB/files/source settings/grants/cursors/logs/audit/task
rows are imported. After startup the normal constructor may create ONE new
environment-backed local storage alias for tenant10031 and its new default
pointer; the helper verifies provider/source/config rather than importing an old
backend. Builtin model YAML upsert and storage initialization may update generated
updated_at fields: those are outside the explicit model/tenant configuration
projection, while all model/config/role/expiry values remain exact.

Root then validates preparation, stops old APP first and confirms its worker has
exited before any target APP starts. Stop old Frontend/DocReader, set retained
components' restart policy `no`, validate cutover, and create the exact target
three descriptors from the sealed original Config/HostConfig with only listed
deltas. Keep original resource limits, user, command, entrypoint, mounts modes,
security, ports and network topology. Target names are in the manifest. APP is
never started against the old DB; no old destructive binary rollback is allowed.
Preserve all old containers/DB0/DB15/files/control/task evidence unchanged.

After root performs `verify`, fresh automatic service follows its existing
fresh-install and real consumer stability gates. The helper does not set control
keys, permits, epochs or source registrations and does not attest canary/ramp.
Only then create a new normal API KB/source with current authorization and test
formats/incremental/delete/restore/revocation on new synthetic assets. Actual
Feishu/provider and REST/browser acceptance remain separately required.
