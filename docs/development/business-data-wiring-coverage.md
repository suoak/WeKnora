# Item 7 application wiring coverage

Checkpoint: 2026-12-26. Base: `8720b5790f3504fdd69fe27f427a589104cd4640` (fetched origin/main).
This is an implementation checkpoint, not a release or business acceptance result.
W3b only is published as Draft PR678, exact head `ca9f6affeaab92881cab65159184e8286e1940bf`.
W3c remains local and unreviewed. No shared test deployment or production application access has occurred.

The approved D0 coordinator decision and design sections 10/12 are the acceptance contract.
Historic live DDL evidence establishes nine tables and 192 columns at the time of capture;
it does not establish current schema, approved joins, metrics, timezone or personnel authorization.
The archived probe account had excessive privileges and no negotiated TLS and must not become an application source.
The owner has now authorized reuse of the original MySQL connection for tightly bounded read-only
schema/semantics validation; source writes, account changes and production KnowHub integration remain forbidden.
This permission does not establish personnel key/table-column authorization or end-to-end acceptance.

| Priority / requirement | Implementation evidence / action | Test evidence | Deployed / real acceptance |
|---|---|---|---|
| P0 default-off config and runtime | `internal/config/business_data.go`, `internal/container/business_data.go`; both switches required; PostgreSQL main DB required; no builder/key callback/background tasks when off | Config defaults/env/redaction tests; container off-path and lifecycle tests added | No / no |
| P0 system key and encrypted credentials | Inject existing `utils.GetAESKey` into reviewed `BuildRuntimeAssembly`; encrypted resolver remains unchanged; fixed startup error | Injection/failure redaction test added; resolver regression still required | No / no |
| P0 maintenance lifecycle | ResourceCleaner cancels maintenance; caller wait bounded to 5 seconds; pools close only after maintenance exits, timeout reports failure | Cancellation/join/idempotence/uncooperative-worker/panic tests added; real PG regression pending | No / no |
| P0 usage attribution | Committed outbox projection maps to trusted caller/principal/key context and go_personal usage; no SQL/rows in adapter | Mapping and invalid attribution tests added; retry/idempotence integration pending | No / no |
| P0 three tools/shared Personal routes | Local W3c adds exact D0 generic schemas, shared identity/protocol routing and frozen business RPC byte bridge; knowledge callback retains original auth/Portal handler | Synthetic-port real HTTP four-family/denial tests added, full package execution pending; classifier focused tests passed | No / no |
| P0 identity separation | Business identity omits Portal/retrieve; request-local identity lookup deduplication; knowledge route still requires original retrieve/workspace/Portal authorization | Focused request-cache test passed; nested-router pure-identity rejection test added; existing real-PG knowledge regression now selects shared composition, execution pending | No / no |
| P0 query authority and execution | Local W3c loads server-owned catalog/grants after durable BEGIN; PG Origin policy checked at admission and finalization | Core unit tests passed; new real-PG authority/discovery/revocation/origin tests added but unexecuted locally | No / no |
| P0 read-only SQL/budgets/cancel | Existing typed DSL/compiler/ACL/EXPLAIN/lease/finalizer retained; no permissive fallback | Exact-commit PG/MySQL timeout, actual termination, concurrency and revocation regression pending | No / no |
| P0 source/dictionary/grants management | Confirmed absent application APIs/pages; implement five D0 modules with JWT SystemAdmin, explicit API-key denial, operation UUID/version conflicts | Authorization, validation, secret canary and real browser tests pending | No / no |
| P0 credential/network/source enablement | Approved endpoint/TLS/read-only/termination gates required; source test must not auto-enable | Real least-privilege test account and TLS evidence unavailable in this worker | No / no |
| P0 real dictionary and semantics | Historical evidence available in design package; current schema/semantics must be confirmed before enabling approved catalog | Date/timezone/decimal/NULL/stable sorting and drift matrix pending; unverified joins/metrics remain disabled | No / no |
| P0 audit and retention | Existing BEGIN/finalizer/outbox/cleanup schema in migration 003075; scheduled retention reads current locked PG policy in cleanup transaction, no local shortening | PG policy90/local1, policy change to7, missing policy no-deletion regression added; real PG execution pending | No / no |
| P0 compatibility/migrations | Base contains PR667/673/675 and migration 003075; no migration changed; shared dispatcher preserves separate content upload and business byte limits | Classifier late-name large-upload test passed; Lite disable and complete knowledge/space regressions pending | No / no |
| P0 delivery gates | Local commit only; separate-model safety review belongs to Coordinator | Full Linux build/CI and test deployment queue required | No / no |

## Local verification

Go executable: `C:/Users/admin/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.11.windows-amd64/bin/go.exe`.

- Plain `go test ./internal/config -count=1` failed in MinGW linking with undefined `__stack_chk_fail`.
- `go test -ldflags=-extldflags=-lssp ./internal/config -count=1` passed, using installed MinGW libssp (no stub).
- Container package verification encountered a native dependency compilation failure: sqlite-vec requires `sqlite3.h`.
- WSL and Docker were not found in PATH or their standard installation paths; Linux verification remains pending.
- Added container tests are not claimed as passing until an executable test result is available.

## W3b reviewed Linux CI evidence

Exact head `ca9f6affeaab92881cab65159184e8286e1940bf`: Go Lint run `51875929448`,
core race `51875929508`, synthetic MySQL `51875929699`, combined PG/MySQL `51875929694`,
and MCP usage `51875929581` succeeded. PG17 run `51875929571` succeeded, including the
ordinary/race required-test checks and the application assembly Linux vet/race job with no-skip checks.
These results supersede the local native compilation limitation for this W3b head only.
They do not execute the local W3c additions or constitute real business acceptance.
Home subsequently verified all checks terminal and found the Go Lint run summary misleading:
job `160384892897` failed three comment/staticcheck findings despite a success run summary.
The exact W3b-only correction is `0731dc3ddefb617b49897efa538f0c3e52341f24`, parent ca9f6aff;
its new-head CI is pending. App and Portal succeeded. PR678 is not yet declared green.

## Confirmed remaining dictionary persistence gap

The current PG catalog persists stable sorting but does not persist verified index prefixes,
primary keys or estimated rows used by compiler cost checks. Consequently filtered queries with
unknown cardinality cannot pass the verified-index requirement through the production PG loader.
Additive metadata persistence and an authorized metadata import are required in the management
increment. Do not infer indexes from stable sorting, invent row counts, or relax compiler rejection.

Local 003076 increment now adds verified index/PK/nullable approximate estimate persistence,
catalog/source-generation binding, strict loading and guarded rollback. Its management importer,
independent review and real PG execution are still pending; this is not closure of the management gap.

## Owner-authorized real MySQL read-only checkpoint

The specified DPAPI material checksum was verified and decrypted only in the current-user process,
then passed through anonymous stdin to a bounded probe. No plaintext credential or business row
was written or emitted. The connection matched the authorized target, login succeeded, and explicit
read-only session/transaction plus MAX_EXECUTION_TIME=5000 were read back successfully.
Nine authorized tables yielded 192 column metadata entries, with per-table counts
52/21/9/15/20/24/31/12/8. Bounded schema projection SHA256:
`237279b72a386ca86330b8be4832aafdb0580a75d053ee593f9f6265e60f3e5b`.
The existing connection did not negotiate TLS. No business rows, heavy query, account change,
source write or write probe was attempted. This proves this probe's read-only controls and metadata
connectivity, not account least privilege, approved business semantics, production suitability or
different-personnel-Key end-to-end acceptance. Current index/PK/estimate import remains unperformed.

Required Linux commands (in an authorized isolated checkout with native dependencies installed):

```sh
go test ./internal/config -count=1
go test ./internal/container -run 'TestBusinessData|TestBuildContainerDependencyGraph' -count=1
go vet ./internal/config ./internal/container
```

Existing businessdata PG/MySQL integration fixtures require dedicated disposable databases;
the PG fixture drops its public schema. Never point these fixtures at shared or business databases.

## External prerequisites

Coordinator must identify an existing authorized Linux runner or arrange reviewed CI, the test-only
MySQL credential delivery mechanism (no secrets in messages), permitted database/table scope,
test personnel/key setup, current dictionary/business semantics evidence and the single test
deployment window on 172.30.232.42. These inputs do not authorize production access.
