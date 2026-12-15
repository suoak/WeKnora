# P0 resource capability authority — Phase 2 worker report

Task `task_bca313fe81b1` / dispatch `ctx_dbf17311a22e`. Worktree
`E:/AIData/orca/WeKnora/recycle-tabs-polish` on `suoak/recycle-tabs-polish`.
Spec: `P0-resource-grant-authority-review-301a0aa1b.md`.

## Status

Implementation and focused tests are done and committed locally (not pushed,
not merged). Windows-runnable suites pass; Linux-only/link-limited suites were
not run here and are listed below with exact commands. No P0 approval, no
completion claim, no live E2E PASS is asserted.

## Commits (local, `suoak/recycle-tabs-polish`)

| Commit | Scope |
| --- | --- |
| `a2fa0925c` | Migration 003072 (sqlite+versioned, up/down), `migration-map.json`, `GrantAuthority` contract, `TaskKBGrant`, `system_task` principal/owner, migration-version test bumps |
| `1193ddd6c` | Issuance/revalidation adapters, `loadFacts` shared composition, catalog `SetGrantAuthority` + fail-closed mint/redeem, v2 derived-token HMAC, 15 focused service tests |
| `0c219d784` | Container DI wiring, narrow trash revocation + 2 recycle tests, FAQ-import worker provenance, MCP endpoint/Personal-key credential tests, `/r/` route tests |

## Schema / contract

`resource_access_grants` gains 13 columns (migration `003072`):
`authority_version`, `issuer_principal_type`, `issuer_principal_id`,
`issuer_user_id`, `issuer_tenant_id`, `credential_key_id`, `owner_type`,
`owner_id`, `knowledge_base_id`, `knowledge_id`, `document_version`,
`content_hash`, `operation`; plus four partial indexes
(`issuer`, `key`, `knowledge`, `owner`).

- Only `authority_version = 1` is redeemable. `0` (every pre-existing row, and
  any older binary during a mixed-version rollout) denies.
- Down migrations **refuse** while any bound row exists: SQLite via a CHECK-guard
  temp table, Postgres via `RAISE EXCEPTION`. Rolling back would convert live
  capabilities into unbound tokens.
- Tokens derive from `HMAC(key, "resource_grant:v2:<resource>:<principal type>:
  <principal id>:<tenant>:<operation>:<window>")`, window = `ttl/2`. v1 tokens
  can never collide with a v2 row.
- `resourceCatalog` holds `access.GrantAuthorityIssuer` /
  `access.IssuedGrantRevalidator`; nil adapter denies both issuance and
  redemption. Wired in `internal/container/container.go` by `Invoke`.

## Behavior coverage

1. **Server-owned issuance** — `newResourceAccessGrant` copies only
   adapter-produced evidence; no request body reaches it. `IssueGrantAuthority`
   denies when principal/caller/resource/tenant/state is unusable.
2. **Issuance = live policy** — web: account active, membership, live Personal
   key (owner + capability + live tenant scope), sorted owner bindings, then the
   KB/share/source/document/policy composition and observed content version.
   Machine: live issuer record + exact binding + machine KB allowlist/share.
   Missing or ambiguous binding denies.
3. **Redemption replays the issuer** — `RevalidateIssuedGrant` re-runs user,
   membership, credential, binding, share/source/document, content hash,
   optional document version, and `ResourceOperationAllowed` in a fresh policy
   phase (no inherited portal snapshot/legacy scope). All failures return one
   message, so invalid and revoked are indistinguishable.
4. **Production composition** — the adapter is the same
   `AssetResourceAccessLoader` the request path uses (`loadFacts` factored out
   and shared). DI wiring proven by `Invoke`; the catalog type-asserts the
   setter and panics at boot if absent.
5. **Operation distinction / error privacy** — `Operation` and `AccessScope`
   must equal `read`; download/retrieve/edit/move/trash/purge all deny
   (`TestResourceGrantAuthorityNeverWidensOperation`).
6. **Narrow trash revocation** — scoped to `owner_type='knowledge'` + the
   trashed `owner_id`, plus unattributable (`owner_type=''`/`owner_id=''`)
   rows; resource-wide fallback only when no other binding claims the bytes.
   Restore never un-revokes.
7. **Presigned** — see residual below.
8. **Fail closed** — no shadow/observe mode anywhere; unsafe down migrations
   refuse.

## Test evidence (Windows, this machine)

Per-command env: `GOSUMDB=sum.golang.org PATH="/e/mingw64/bin:$PATH"
CGO_CFLAGS="-I/c/Users/admin/AppData/Local/Temp/cgo-includes" CGO_LDFLAGS=-lssp`.

```
ok  internal/application/service   ( -run 'Grant|AssetResource|ResourceCatalog|ResourceReference|KnowledgeFAQ' )
ok  internal/mcpserver
ok  internal/router
ok  internal/types
ok  internal/application/access
ok  internal/assetlifecycle/recycle
ok  internal/database              ( -run 'TestSQLiteMigrations…|TestMigration' )
```

Focused new tests: 15 in `asset_grant_authority_test.go`, 2 in
`resource_grant_credential_test.go`, 5 in `router_resource_grants_test.go`
(incl. 12-case access-loss table), 2 in `recycle/store_test.go`.

**Bug found and fixed by the new test:** redemption of a Personal-key grant
denied unconditionally, because `liveCredentialFor` asserted the *request*
scope's capability set and redemption passes a skeleton scope. Redemption now
derives the capability from the persisted operation and lets the live key row
decide. Without `TestMCPResourceURLsPersistPersonalKeyCredential` this would
have shipped as "every Personal MCP link 404s".

### Environment-limited, not code failures

- `internal/container` — **build fails**: static DuckDB link needs `-lrstrtmgr`,
  absent from MinGW 8.1 (`cannot find -lrstrtmgr`). Pre-existing.
- `internal/application/repository` — 2 failures, both OS-level:
  `TestRetiredFileMissingBasenameKeepsSymlinkDirectoryProtection` (symlink
  privilege) and `TestKBDeletionMetadataScope` (`TempDir RemoveAll` file lock).
- `internal/application/service` full run — 30 failures, none in grant/resource
  suites; causes are sandbox `sync: Access is denied`, `TempDir` file locks,
  SSRF rejecting `example.com`/`api.e2b.app` → `198.18.x.x`, and
  `SID runtime key file unavailable` (no SSH/DPAPI access per constraints).
  Full service package also cannot link on Windows due to DuckDB; the DuckDB
  test file was set aside for the run and restored byte-identical.

### Not run here — needs Linux/PG runner (Coordinator)

```
cd <repo> && CGO_ENABLED=1 go test ./internal/application/service/ -count=1
cd <repo> && go test ./internal/container/ ./internal/application/repository/ -count=1
```

Postgres-dialect paths exercised only through the pg-typed recycle fixture (it
ran under `sqlite`+`postgres` subcases; the Postgres subcase is skipped without
a live PG). `migration_3046_reconciliation_test.go` PG cases likewise not run.

## Residual risks / compatibility

- **Mixed-version rollout**: an older binary still mints `authority_version=0`
  rows, which the new binary 404s. Intended (fail closed) but user-visible for
  in-flight IM/embed links during the window. Provider-native URLs already
  issued keep their own TTL.
- **Provider-native presigned** (`/api/v1/files/presigned`): signature+expiry+
  tenant checks plus the existing legacy-file gate (`legacyFilePreflight` /
  `guardLegacyFileReader`); it now goes through the protected application path.
  It is **not** retractable — a signed native URL stays valid for its TTL even
  after the document is trashed. Residual TTL = signing TTL (≤24h observed in
  `Cache-Control`). No credentials rotated, no assets rewritten.
- **Cross-tenant machine share semantics** unchanged: machine issuers are
  authorized by their own live record + share, never a borrowed membership.
- **Windows MinGW limitation**: anything linking DuckDB (service, container)
  cannot build here. Real service-package acceptance must run on Linux.

## Files

New: `internal/application/service/asset_grant_authority.go`,
`asset_grant_authority_test.go`, `asset_grant_revalidation.go`,
`internal/mcpserver/resource_grant_credential_test.go`,
`internal/router/router_resource_grants_test.go`,
`migrations/{sqlite,versioned}/003072_resource_grant_authority.{up,down}.sql`.

Modified: `internal/application/access/resource_authorization.go`,
`internal/application/service/{asset_resource_access.go,resource.go,
resource_test.go,knowledge_faq_import.go}`,
`internal/assetlifecycle/recycle/{store.go,store_test.go}`,
`internal/container/container.go`, `internal/types/{resource.go,principal.go}`,
`internal/mcpserver/{resource_urls_test.go,scope_test.go}`,
`internal/testutil/documentaccess/fixture.go`,
`internal/database/migration_*_test.go`,
`internal/application/repository/*_test.go`, `migrations/migration-map.json`.

Untouched per ownership: UI, STATUS.md, ops scripts, `asset_lifecycle.go`,
`knowledge_housekeeping.go`, new asset cancellation/compensation files.
