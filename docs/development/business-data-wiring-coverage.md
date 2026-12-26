# Item 7 application wiring coverage

Checkpoint: 2026-12-26. Base: `8720b5790f3504fdd69fe27f427a589104cd4640` (fetched origin/main).
This is an implementation checkpoint, not a release or business acceptance result.
No shared test deployment, production access, push or PR has been performed.

The approved D0 coordinator decision and design sections 10/12 are the acceptance contract.
Historic live DDL evidence establishes nine tables and 192 columns at the time of capture;
it does not establish current schema, approved joins, metrics, timezone or personnel authorization.
The archived probe account had excessive privileges and no negotiated TLS and must not become an application source.

| Priority / requirement | Implementation evidence / action | Test evidence | Deployed / real acceptance |
|---|---|---|---|
| P0 default-off config and runtime | `internal/config/business_data.go`, `internal/container/business_data.go`; both switches required; PostgreSQL main DB required; no builder/key callback/background tasks when off | Config defaults/env/redaction tests; container off-path and lifecycle tests added | No / no |
| P0 system key and encrypted credentials | Inject existing `utils.GetAESKey` into reviewed `BuildRuntimeAssembly`; encrypted resolver remains unchanged; fixed startup error | Injection/failure redaction test added; resolver regression still required | No / no |
| P0 maintenance lifecycle | ResourceCleaner cancels maintenance; caller wait bounded to 5 seconds; pools close only after maintenance exits, timeout reports failure | Cancellation/join/idempotence/uncooperative-worker/panic tests added; real PG regression pending | No / no |
| P0 usage attribution | Committed outbox projection maps to trusted caller/principal/key context and go_personal usage; no SQL/rows in adapter | Mapping and invalid attribution tests added; retry/idempotence integration pending | No / no |
| P0 three tools/shared Personal routes | Confirmed missing: PersonalServer currently requires knowledge; names are list_data_tables/get_data_table_schema/query_business_data; implement D0 schema and final RPC byte bridge | Four family combinations, live stateless HTTP, discovery/call, no spool double write pending | No / no |
| P0 identity separation | Existing business identity provider deliberately omits Portal/retrieve requirements; shared router still uses knowledge-only middleware; split family authorization required | Existing identity tests present; shared route cross-user/tenant/revoke tests pending | No / no |
| P0 query authority and execution | Reviewed PG catalog/grant loaders and executor exist; server must load snapshots, never accept authority from client | Existing pure/PG/MySQL tests require rerun on exact final commit; not yet revalidated | No / no |
| P0 read-only SQL/budgets/cancel | Existing typed DSL/compiler/ACL/EXPLAIN/lease/finalizer retained; no permissive fallback | Exact-commit PG/MySQL timeout, actual termination, concurrency and revocation regression pending | No / no |
| P0 source/dictionary/grants management | Confirmed absent application APIs/pages; implement five D0 modules with JWT SystemAdmin, explicit API-key denial, operation UUID/version conflicts | Authorization, validation, secret canary and real browser tests pending | No / no |
| P0 credential/network/source enablement | Approved endpoint/TLS/read-only/termination gates required; source test must not auto-enable | Real least-privilege test account and TLS evidence unavailable in this worker | No / no |
| P0 real dictionary and semantics | Historical evidence available in design package; current schema/semantics must be confirmed before enabling approved catalog | Date/timezone/decimal/NULL/stable sorting and drift matrix pending; unverified joins/metrics remain disabled | No / no |
| P0 audit and retention | Existing BEGIN/finalizer/outbox/cleanup schema in migration 003075; scheduled retention reads current locked PG policy in cleanup transaction, no local shortening | PG policy90/local1, policy change to7, missing policy no-deletion regression added; real PG execution pending | No / no |
| P0 compatibility/migrations | Base contains PR667/673/675 and migration 003075; no migration changed in this checkpoint | Lite disable and existing Personal knowledge/space regressions pending | No / no |
| P0 delivery gates | Local commit only; separate-model safety review belongs to Coordinator | Full Linux build/CI and test deployment queue required | No / no |

## Local verification

Go executable: `C:/Users/admin/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.11.windows-amd64/bin/go.exe`.

- Plain `go test ./internal/config -count=1` failed in MinGW linking with undefined `__stack_chk_fail`.
- `go test -ldflags=-extldflags=-lssp ./internal/config -count=1` passed, using installed MinGW libssp (no stub).
- Container package verification encountered a native dependency compilation failure: sqlite-vec requires `sqlite3.h`.
- WSL and Docker were not found in PATH or their standard installation paths; Linux verification remains pending.
- Added container tests are not claimed as passing until an executable test result is available.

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
