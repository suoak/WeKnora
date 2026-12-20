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
resource metadata, MySQL MainPID reads and (only during `verify`) exact-origin
HTTP GET readiness. It never starts/stops containers,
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
| `verify` | Create/start exactly the three pinned target components | Declared Docker checks healthy; exact-origin APP health and source/schema ready; original components stopped; exact image/binary/config/namespace pins; all three roots empty after readiness, no business fixtures |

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

The dedicated Redis is `knowhub-feishu-single-redis-20261211`. The earlier helper
observed DB1 with zero keys/no live clients, but its configured-container scan was
incomplete. That earlier manifest is superseded: the corrected inventory is
runtime NOT_RUN in this follow-up, and root must regenerate/review the manifest.
DB1 is only a preliminary candidate, not reserved. Root must hold the original execution lease through final
zero-DBSIZE/no-client/no-configured-consumer recheck and target start. On collision,
stop. Do not auto-select another DB, FLUSH, DEL, RESTORE or copy keys. Keep existing
REDIS_PREFIX and WEKNORA_REDIS_NAMESPACE bytes unchanged. Old key-count changes
can reflect expiry or prior consumer activity: counts alone do not prove task
preservation, and the helper never reads task payloads or old control values.

The corrected scanner enumerates actual existing container IDs (maximum1024),
then projects only ID/name/running/network metadata and narrow Redis/PG endpoint
ENV selectors. It does not inspect a guessed historical name or read unrelated
password ENV. Endpoint URLs/DSNs are parsed privately and never printed; only
normalized matching-service usage is retained. Docker DNS aliases are matched
on shared network IDs, and direct IPv4/IPv6/published-host endpoints are matched
to the exact Redis/PG containers. Redis URL path/query DB and REDIS_DB/ADDR must
agree; duplicate, malformed, multi-host, missing or conflicting selectors block.
Running applications are identified by actual original/new SQL or queue
namespace use, not by names. Retained stopped configured consumers also reserve
their Redis DB. During verify ONLY the exact target APP ID AND manifest name are
excluded from competitor checks; all image/binary/config/mount pins still apply.
Any other configured consumer of the reserved DB blocks, including alternate names
or aliases. Containers with no endpoint selectors are not assumed to use DB0.

Root's prior read-only inspect was BLOCKED at the former256-ID bound; its receipt
`isolation-inspect-e2e24df2abdf405db38f3c5bc0fbbada.json` remains immutable.
Root independently observed398unique IDs/25870bytes; this follow-up does not
repeat that live observation. The capacity correction still scans EVERY ID:
ASCII lowercase64-hex IDs, unique, at most1024 and66560input bytes; batches of64
through the same narrow template. Each batch must return exactly its requested
ID set with no missing/duplicate/extra/malformed IDs. Per-batch projection cap is
1MiB, combined ID+projection cap8MiB, inventory deadline60seconds, each Docker
command at most15seconds and never beyond the remaining deadline. Counts/bytes/
batches/elapsed are recorded; unknown partial inventory blocks. No name filter,
new competitor exemption, cleanup or mutation is introduced. Corrected live
inventory is NOT_RUN by this worker; root must re-inspect independently.

Published endpoint matching uses Docker's actual `NetworkSettings.Ports`, never
an empty/requested ephemeral `HostConfig.PortBindings` port. Unresolved, malformed
or duplicate binding metadata blocks with a safe code. Host-network peers may use
loopback on a same-family wildcard binding: IPv4 `0.0.0.0` does not attest IPv6,
and IPv6 `::` does not attest IPv4. Bridge peers' loopback stays local to that
container. `localhost` is conservatively checked as both standard loopbacks,
one family at a time, without DNS/network requests; a possible match reserves
the namespace. All timestamp readers normalize a terminal `Z` to `+00:00` before
Python3.9-compatible parsing and require an explicit timezone.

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

All three directories remain strictly empty before startup AND at verification.
`file/local.go:CheckConnectivity` only stats the file root.
`feishu_personal_manifest.go:newPersonalManifestStore` creates `.write-check-*`
and removes it before successful initialization. `docreader/config.py` merely
selects the image output path; parser output directories/files are created by
parse requests, not evidence of a persistent startup artifact. The review's
suggestion that DocReader may leave startup files was speculative; no persistent
startup file or empty subdirectory is whitelisted. The corrected collector samples
roots again AFTER readiness. A transient probe/nonempty observation remains
BLOCKED; root may repeat only the read-only observation after readiness, retaining
the failed receipt, without deleting anything or retrying a mutation. Never follow
child symlinks, inspect cached source bytes, or allow unknown files by name pattern.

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

Three other normal fresh migration seeds are allowed only as exact singletons:

| Table / source | Required semantic row |
| --- | --- |
| model_catalog_configs /003019 | id1, version0, overlay `{"providers":{}}`, history `[]`, updated_by empty |
| source_id_link_policy_state /003030 | id1, enabled true |
| evaluation_run_admission /003057 | id1, revision0 |

These tables are NEVER copied from the old database. Their full rows and exact
counts are independently checked in the new database. The model catalog's sole
generated updated_at must fall between the manifest's pre-creation server time
and current server time; no historical timestamp substitution. The usage rollout
marker must have exact migration-defined metadata and equal fresh value/created_at/
updated_at instants. Surrogate IDs/timestamp spelling are not copied from old data.
The final3072 migration-chain INSERT audit also checked000006/000008/000043/
000045/000050/000063/000065/000090/003011/003021/003031/003035/003037/003045/
003060: those inserts depend on existing rows or future triggers, yielding no
additional rows in an empty database. Unknown nonempty tables or extra/tampered
seed rows still block; allowing a table name alone does not authorize its contents.

Only at `verify`, the normal startup constructor may add exactly one
`usage.analytics.collecting_since` row. Source `usage_analytics.go` repository
EnsureCollectingSince and service InitializeUsageAnalytics (container.go:629)
require value_type string, category internal, description exactly
`Internal Usage Analytics collection epoch.`, false secret/restart flags and
empty last_modified_by. The helper validates every projected field, a positive
generated row ID, and a canonical UTC RFC3339Nano value equal to CreatedAt and
UpdatedAt at PostgreSQL microsecond precision. The instant must lie between
the current target APP StartedAt and current database server time. Missing,
duplicate, changed, future or historical rows block; every pre-start phase still
rejects this marker. This is not a prefix allowance and imports no old analytics
epoch; all other settings checks remain unchanged.

Before APP startup, source/business/resource/queue/outbox/private OAuth tables,
old lifecycle/hold ledgers, storage backend bindings and vector-store overrides
must be empty. No original KB/files/source settings/grants/cursors/logs/audit/task
rows are imported. After startup the normal constructor may create ONE new
environment-backed local storage alias for tenant10031 and its new default
pointer; the helper verifies provider/source/config rather than importing an old
backend. Builtin model YAML upsert and storage initialization may update generated
updated_at fields: those are outside the explicit model/tenant configuration
projection, while all model/config/role/expiry values remain exact.

During `verify` only, the one explicitly identity-pinned YAML builtin may have
a different `parameters.api_key` ciphertext because startup upserts parameters
through ModelParameters.Value and AES-GCM generates a new random nonce. Model
identity/count, builtin/YAML ownership and every other full-row field/parameter
remain exact. The exception requires unchanged pinned YAML/config bytes, target
image/source and the same valid encryption key in original/current runtimes.
Both strict source-format envelopes must authenticate and decrypted credential
bytes must compare equal in constant time. Only a boolean comparison result is
used; no key/plaintext is logged, hashed, reported or placed in serialized rows.
Malformed/missing/changed keys, broken tags, other identities or fields block;
pre-start copied models remain byte exact. There is no general secret-field
normalization or database credential rewrite, and original expiry is unchanged.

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

For readiness, every declared Docker Healthcheck must report healthy; starting,
missing or unhealthy state blocks. A container without a declared check is
attested only as running with its pinned image/config, never labeled healthy.
The APP additionally requires GET `/health`200 and authenticated GET
`/api/v1/system/info`200 at the fixed existing origin
`http://172.30.232.42:8080`, matching exact target commit and Schema3072.
Proxy discovery and cross-origin redirects are disabled; responses are bounded
and raw bodies/tokens are not reported. This HTTP proof supplements, never
replaces, the running binary/image and namespace/config attestation. No live
readiness or corrected container-inventory execution was performed in this fix.

Running-executable attestation reads PID1's Name/Uid/Gid from `/proc/1/status`
and requires WeKnora with all real/effective/saved/fs UIDs and GIDs exactly1000.
The pinned `scripts/docker-entrypoint.sh:68` uses `exec gosu appuser`; Docker's
configured exec user remains root. Only after that identity guard, the helper
uses `docker exec --user 1000:1000 ... sha256sum /proc/1/exe`. This read uses the
application's existing unprivileged identity, adds no capabilities and changes
no runtime User/security settings. Malformed/missing/duplicate identity metadata,
denied reads and invalid/mismatched hashes block; there is no installed-file
fallback. Exact target image/source/config and final binary hash checks remain.

Root's reviewed executor must build creation HostConfig through
`rewrite_isolation_hostconfig(original_HostConfig, changes)`. It rewrites BOTH
string Binds and typed Mounts sources, requires exact old source and bind type,
applies every declared destination exactly once and rejects duplicate/shadowed
or unknown destinations. All mode/read-only/propagation/security/resource fields
are preserved. `verify_isolation_mounts(prior_record, actual_record, changes)`
checks the resulting HostConfig AND Docker's complete resolved Mounts, so a
descriptor-only success is insufficient.

Strictly after CREATE and all network CONNECT operations, BEFORE first START,
call `pre_start_mount_gate(prior_record, created_record, changes,
expected_Config, expected_image_id, target_name)`. It requires a never-started
created container (Running false, PID0, RestartCount0, zero StartedAt), exact
image/name, complete Config except generated Hostname, network identity/aliases,
HostConfig and resolved mounts. Failure leaves the new stopped container as
evidence; no retry, automatic cleanup or START is authorized. This mount gate
is necessary but does not replace current authorization, incident clearance or
the independent old-root audit. Retained failed APP1 must never be restarted.


## Resume the already migrated, still pristine owned database

This is an explicit read-only validation path, not a migration/create/copy action.
The original no-collision inspect and failed preparation receipts remain immutable.
The preparation stopped at schema comparison AFTER directory creation, template0
DB creation and successful pinned-image official migration. Do not rerun migrations,
drop/recreate the database, import old extension tables, or reinterpret that receipt
as overall PASS. The original manifest still expires one hour after its original
server timestamp; it is never restamped.

Root alone may restore the six missing, already-installed vendor capabilities in
the SAME new DB after independent review: fuzzystrmatch1.2, pg_ivm1.13,
pg_stat_statements1.11, postgis/postgis_tiger_geocoder/postgis_topology3.6.2.
Use exact VERSION pins and verified dependency order (fuzzystrmatch, postgis,
tiger, topology; pg_ivm/stat independently), no CASCADE/package installation,
old/template writes or implicit migration replay. Check exact installed state before
any action; partial/unknown outcomes stop for fresh explicit review. Existing up
migrations reference none of these six, so adding them after official migration
changes no application migration branch.

Source comparison remains exact except the two audited complete-definition byte
forms per explicit identity in `ATTESTED_SCHEMA_FORMS`:18 functions,33 CHECK
constraints, and public.embeddings/embeddings_search_idx. Each pair is pinned by
SHA256, so there is NO regex/token/whitespace normalization at runtime. This rejects
changed quoted strings, SQL terms, enum values, tokenizer options, duplicate objects,
new identities and all other formatting variants. The full normalized-LF official
migration chain000000..003072 is independently pinned by
`SOURCE_CHAIN_LF_SHA256`; normalization of source-file line endings does not grant
normalization of database definitions. Legacy write-fence source is its final003051
replacement, not003047. All schema categories,30 triggers, clean3072, columns,
constraints/indexes/functions outside the finite pairs remain exact.

Independent vendor proof is mandatory (`--vendor-proof PATH` plus its exact file-byte
`--vendor-proof-sha256`). The accepted protocol is `knowhub-vendor-reference/v1`,
row rule `utf8-length-colon-jsonb-C/v1`. Root's separate reviewed template0 reference
DB uses the SAME pinned PostgreSQL container/image and23 installed artifact
path/size/SHA256 tuples, ONLY the six vendor extensions, no APP/migrations/old rows.
It has a separate name and OID; it never becomes the acceptance database. Original
execution admission is `ADMITTED` with its actual snapshot,8GiB disk and10GiB peak,
not a fabricated PASS admission. Proof records exact extension versions/namespaces/
relocatability, ordered logical extconfig schema.relation names and conditions
(NULL stays NULL), and all38 six-extension base relations INCLUDING zero-row tables.
Columns include ordinal/name/type namespace/type name/typmod/null/default/identity/
generated. For every table the proof has count and SHA256 of concatenated canonical
rows: `to_jsonb(row)::text`, sorted `COLLATE "C"`, each framed as decimal UTF8 byte
length + colon + rowtext, duplicates preserved, JSON null retained; zero rows hash
empty bytes. Target collects the same bounded metadata/digests independently.
No source rows leave PostgreSQL. Root reference proof, never old spatial_ref_sys or
target observations, supplies expected vendor counts/hashes. The collector caps
100000 rows/16MiB per relation and32MiB aggregate canonical row bytes.

This includes8500 pristine public.spatial_ref_sys rows and all Tiger/Topology
vendor seeds and empty tables; no generic extension-owned-table exemption exists.
The pg_search internal cache is outside the SIX-extension reference and remains
under official application migration behavior; this does not permit old cache/data
copying. All existing public application table/seed/whitelist checks remain active.
Changing a vendor membership, column, null/empty config distinction or one row
blocks. Missing independent proof blocks; the helper cannot certify target content
against itself.

If the original preparation manifest has expired, root has explicitly authorized
ONE linked `reinspect-prepared` observation before any whitelist copy or target
start. Supply ORIGINAL manifest/digest, current actual lease PID, vendor proof,
and `--preparation-evidence PATH --preparation-evidence-sha256 BYTE_SHA256`.
The local evidence packet uses these exact fields (each referenced file is byte
pinned and duplicate JSON keys are rejected):

```json
{
  "protocol": "knowhub-prepared-reinspection/v1",
  "inspect_receipt": {"path": "original-inspect-PASS.json", "sha256": "64hex"},
  "preparation_receipt": {"path": "original-partial-prepare.json", "sha256": "64hex"},
  "first_oid_evidence": {"path": "original-read-only-vendor-evidence.json", "sha256": "64hex"}
}
```

The first-OID evidence is the independently captured `READ_ONLY_VENDOR_EVIDENCE`
packet with postgres identity, observed_utc and metadata[exact_new_db].database.
The creation receipt DID NOT capture OID. The helper explicitly records
`first_observed_after_creation`; it does not invent historical OID proof. It combines
that first witness with original unique-name/no-collision manifest, successful
exact migration container/image/exit/direction/database and original creation
start/finish window. Both fresh generated seed timestamps must remain in that
original migration window. Current DB OID/name/owner/locale/ACL, empty roots, all
pristine application/vendor rows, current unchanged auth/config, current Redis
isolation and source/image/migration pins are independently rechecked under the
real currently held lease and fresh resource admission. No target may exist and
only the original APP may run. No auth/business/control/task rows may yet be copied.

On PASS the helper writes a NEW uniquely named private DPAPI linked manifest and
separate immutable receipt/observation. It retains original inventory, issued time,
receipt hashes and original expiry; its distinct checked-at timestamp permits only
remaining operations for one hour and does not refresh identity/session expiry,
old task authority or prior resource proof. It binds the complete current prepared
DB identity for every subsequent validate-prepare/validate-cutover/verify. A linked
manifest cannot renew itself again, and any copied rows or unknown partial state
prevents this pristine reinspection. A later independently reviewed phase is needed
if that distinct window expires. Never overwrite the original failure or first-OID
witness. Root must use the newly emitted manifest/digest for later phases, perform
the exact current whitelist copy separately, then run ordinary validate-prepare.

Offline validator results are not runtime acceptance. All remote collection,
extension installation, whitelist copy, lease acquisition and cutover remain
root-owned. Retained old A/hold/revision evidence stays untouched and read-only.


## This mount incident: CREATE-only, no START or acceptance clearance

The retained APP1 actually mounted the old files, staging and APP docreader roots
through typed HostConfig.Mounts. Its stopped state is evidence, not a validated
isolated runtime. Old file ctimes and staging root timestamps changed during
startup; entrypoint chown and the staging write-check explain possible mechanisms,
not proof of historical content preservation. The complete prior-tree byte status
remains NOT_PROVEN. No collection or partial hash match is promoted to unchanged.

Only this exact incident supports `attest-mount-repair`. Inputs are the original
linked manifest/digest and `--incident-evidence PATH` plus its exact byte SHA256.
Packet protocol `knowhub-mount-incident/v1` has original_manifest_sha256,
app1_evidence_name and five exact {path,sha256} references: failure_receipt,
failure_observation, containment_receipt, forensic_observation, forensic_receipt.
All five artifact hashes, APP1 ID and original containment time are explicitly
pinned in source; no substitute audit_clearance is accepted. The existing linked
manifest and expiry remain untouched. The separate CREATE-only deadline is fixed
to original containment plus3600seconds:03:15:33.240708UTC on2026-12-16. It is never
based on a new inspection time and cannot authorize normal verify after expiry.

Root's reviewed executor may call `load_mount_incident(packet, sealed,
original_manifest_digest, decrypt_bytes)` for PRIVATE evidence context, collect a
fresh actual remote_probe snapshot with phase attest-mount-repair and exact
incident_app_id while holding the original lease, then call
`attest_mount_repair(sealed, live, incident)`. The fresh snapshot exposes retained
APP1 as incident_app, original admission as resource_admission and verified
execution_lease_pid. Current authorization/expiry, original lineage/config/source,
clean schema/vendor/seed proofs, zero business/source/task/private rows, empty new
roots, exact retained peers and namespace consumers are independently rechecked.
Only the exact stopped, restart=no, receipt-linked APP1 may be excluded as a
reserved namespace consumer. Missing APP1 or a restart/config change blocks.

Retained resolved Mounts are compared with
`mounts_equal_by_destination(expected, actual)`: both lists require unique
absolute Destination keys, then complete mount objects are destination-sorted
and compared without dropping any field or changing any Source/options/type.
Duplicate/malformed metadata still blocks. Root's immediate pre-write caller
must use this same function for Mounts while keeping Image/Config/HostConfig
comparisons exact. This handles only the proven actual list permutation; it
does not make old mount sources valid for a running or repaired APP.

The safe result protocol is knowhub-create-only-mount-repair/v1 with original
manifest and packet hashes, app1_id/evidence_name, fixed deadline_utc, validated_utc,
replacement_id, allowed_operations=[CREATE_ONLY], start_allowed=false,
business_resume_allowed=false, historical_full_tree_bytes=NOT_PROVEN and both
original/provisional restart policies. No renewed manifest or original proof time
is emitted. `assert_mount_repair_operation(attestation, 'CREATE_ONLY')` requires
freshness and no existing replacement; START/business/cleanup operations always
fail, even if an operation list is forged. Root's separate reviewed executor owns
rename/create/connect only and retains faulty APP1; this helper performs no action.

For provisional APP2 use rewrite_isolation_hostconfig(..., create_only=True) and
pre_start_mount_gate(..., create_only=True). This explicitly changes only the new
APP2 RestartPolicy to no/0; the original baseline policy is preserved, not edited
to fool comparison. APP2 must remain created, never started; readiness applies
only to retained Frontend/DocReader. T1 startup marker is pinned byte-exact to the
immutable APP1 observation within its startup/containment window and is never
rewritten to APP2 time. Its presence in this post-start database does not imply
pristine preparation. Full historical byte evidence or separate explicit user
acceptance of evidence gaps is required before any further START authorization;
none exists in this contract. Actual creation and forensic review remain root-owned.

A never-started created container may expose empty endpoint NetworkID fields.
Only the pre-start gate accepts those empty strings with explicit optional
`network_records={exact_name: independent_docker_network_inspect_record}` proof.
Every Name/Id must match the baseline exactly; all expected names and unique IDs
are required. Missing/duplicate/wrong proof, a nonempty mismatching endpoint ID,
changed aliases, or any non-created/previously-started state blocks. The collector
independently executes network inspect for exact target endpoint names and stores
only Name/Id as target_network_records. Created-only repair passes this proof to
the gate; ordinary running verification still requires exact endpoint IDs and
does not use this exception. No network connect/create/START is performed.


## Separate exact APP2 user-authorized start window

The subsequent explicit instruction `接受这个限制，启动隔离应用，继续验收，旧数据保持只读。`
authorizes exact APP2 only, while accepting the recorded historical evidence gaps.
This is a distinct operation, not reinterpretation of CREATE_ONLY start_allowed=false.
Original manifests, their expiry, containment deadline and T1 remain unchanged.
The new fixed deadline is2026-12-16T03:40:00+00:00, never inspection-time based.

Pure interfaces: load_app2_start_clearance(packet,sealed,incident),
attest_authorized_app2(sealed,live,incident,clearance,phase), and
assert_authorized_app2_operation(proof,operation). Phases are authorize-app2-start
and verify-authorized-app2; operations START and VERIFY respectively cannot be
interchanged or used for create/restart/delete. The exact packet protocol is
knowhub-authorized-app2/v1 with user_instruction, app2_id, source_sha, deadline_utc
and last_attestation={path,sha256}. It pins exact APP2 ID400ed3efa26adb602f4cc1808104b992f782c730d73731f207c2a17153453cc3,
source3d42dd733d32f8f0dd7cd468f1717291251484ca and immutable8417f2 receipt hash
40735e685fb41b36e6db6183e1c153325930968d1c09bcd73200858ee2170b30.
CLI takes --start-clearance PATH/--start-clearance-sha256 plus original linked
manifest/incident packet and real lease parameters. No new manifest is issued.

START validation independently rechecks current unexpired authority/roles,
retained APP1, schema/vendor/seed/zero-business proofs, namespaces/mounts/config,
created-never-started APP2 and independent network records. RestartPolicy stays
no/0. Running validation additionally requires all3 running/declared health,
actual sameUID process hash7c015ccee0d664504e0e466781687bca6d6cee2a75aa0163711f38bff20fb30b,
HTTP commit3d/schema3072 and exact attached network IDs, never created-ID fallback.
The original T1 marker stays byte-exact and builtin credential reseals still require
strict authenticated equality. Historical full-tree bytes remain NOT_PROVEN;
accepting evidence gaps does not manufacture preservation proof. Root owns exact
START, any separately authorized containment, proxy checks and runtime execution.
This read-only helper performs no controls and grants no general deployment or
old-data write authority. Both assertions keep strict120second freshness and the
new fixed deadline; no old authority/session/task proof is renewed.
