# Final Worker Report: Independent Review (`e7d289b2d`) & Real PostgreSQL H2 Repository Tests (`ea22eca82`)

- **Task ID:** `task_96a5a770f1a3`
- **Dispatch ID:** `ctx_59566d3432c5`
- **Worker Session:** `orca_session_id:181808a1-871c-45b7-871a-f795bacaa0f4`
- **Coordinator Session:** `orca_session_id:8a1bebc5-1d5c-4537-9eaf-f2e812aef174`
- **Workspace / Branch:** `E:/AIData/orca/WeKnora/codex-restored-generation` (`suoak/codex-restored-generation`)
- **Starting HEAD:** `5aec4187b` (verified clean before fast-forward)
- **Fast-Forward Target (Reviewed HEAD):** `e7d289b2d24f562bac200de9f424440375a55e70`
- **New Test Commit HEAD:** `ea22eca82284869864881c0681e782337c332e93` (`test(resources): add isolated PostgreSQL H2 integrity CAS and row-lock expiry tests`)
- **Modified / Added Files:** `internal/application/repository/resource_integrity_postgres_test.go` only (zero production or existing test file edits; not pushed)
- **Actual Model:** `UNKNOWN` (not externally verified)

---

## Part 1: Independent Review of `174c1848a`, `54bf1f8bd`, `4a86b83dc`, `e7d289b2d`

Earlier intermediate handoff sent via Orca (`messageId=msg_22d07886609c`, detailed review notes also in `review-e7d289b2d.md`). Verdict: **Changes requested (2 concrete production bugs + 1 test coverage gap; no full P0 approval).**

### Finding 1 [High]: Tenant API machine grants persist compatibility human `UserID` into `IssuerUserID` and `Caller.UserID`
- **Files / Lines:**
  - `internal/application/service/asset_grant_authority.go:280-287`
  - `internal/application/service/asset_grant_api_policy.go:26, 92-95, 109-121`
  - Related production code: `internal/middleware/auth.go:631-642`, `internal/types/context_helpers.go:152-155`, `internal/types/resource.go:144-146`, `internal/application/access/knowledgebase.go:104`
- **Details:** Production `attachAPIKeyAuthContext` calls `userService.GetUserByTenantID` and attaches a real workspace user ID (not `"system-<tenant>"`) as `caller.UserID` whenever the tenant has any user. Because `issueMachineAuthority` only clears `issuerUserID` when `types.IsSyntheticUserID(issuerUserID)` is true, `PrincipalAPITenant` and `PrincipalAPIExternalUser` grants persist that unrelated human user ID into `resource_access_grants.issuer_user_id`. `liveTenantAPIGrantContext` then copies `grant.IssuerUserID` into `Caller.UserID` for `access.ResolveKB`, and `tenantAPIKnowledgeAllowed` does not explicitly reject `feishu_private_kbs` independently of GORM `PrivateKBGuards` (unlike `asset_resource_access.go:155-158`). If `PrivateKBGuards` is absent, `kb.PrivateOwnerID != request.Caller.UserID` would falsely pass for that compatibility user; even with guards enabled, the grant ledger and derived token keys (`service/resource.go:484`) are polluted with an incidental human user. `asset_grant_api_credential_test.go:23-26` missed this because it only tests `"system-1"`.
- **Required Fix:** Unconditionally set `issuerUserID = ""` for machine principals in `issueMachineAuthority`, require `grant.IssuerUserID == ""` (and construct `Caller.UserID: ""`) in `liveTenantAPIGrantContext`, explicitly reject `feishu_private_kbs` in `tenantAPIKnowledgeAllowed`, and add a regression test using a real tenant `UserID` (`"A"`).

### Finding 2 [Medium]: Multi-binding resources abort issuance on first incompatible `OwnerType` for scoped tenant API keys
- **Files / Lines:**
  - `internal/application/service/asset_grant_authority.go:311-313`
  - `internal/application/service/asset_grant_api_policy.go:77-87`
- **Details:** `issueMachineAuthority` sorts bindings by `OwnerType` (`"knowledge"` before `"message"` and `"temporary_document"`). Commit `174c1848a` changed `liveMachineIssuer` for tenant API principals to call `liveTenantAPIGrantContext`, which now enforces owner-type-dependent policy (`retrieve` for `knowledge`; `chat` + `!IsKnowledgeBaseRestricted()` for non-`knowledge`). However, `asset_grant_authority.go:311-313` still immediately returns `ErrForbidden` on `!l.liveMachineIssuer(db, grant)` instead of `continue`ing. On a shared resource bound to both `knowledge` and `message`/`temporary_document`, a legitimate `chat`-only tenant API key fails on the first `"knowledge"` binding and aborts before evaluating its authorized `"message"`/`"temporary_document"` binding.
- **Required Fix:** Separate global issuer liveness (active tenant, live tenant key, principal mode) from per-binding owner-type capability/scope checks (or `continue` past per-binding tenant-API capability mismatches) and add a multi-binding regression test.

### Finding 3 [Low / Coverage Gap]: Missing mid-stream `Read` revocation test on `/r/:token` and uncovered tenant-API branches
- **Files / Lines:**
  - `internal/router/router_resource_grants_test.go:141-164`
  - `internal/application/service/asset_grant_api_credential_test.go:15-154`
- **Details:** `TestResourceGrantHTTPRechecksIssuerAfterStorageOpen` revokes inside `GetFile` (covering `router/files.go:336-341`), not mid-stream during `reader.Read` via `guardAnonymousFileReader` (`router/files.go:349`, `router/anonymous_files.go:12-22`). `asset_grant_api_credential_test.go` also lacks coverage for cross-tenant org-shared KB read vs download (`retrieve` vs `full_access`), `temporary_document` bindings + KB-restricted `chat` denial (`asset_grant_api_policy.go:81-83`), `signed_token` missing/corrupted secret denial (`asset_grant_api_policy.go:66-71`), and HTTP `/r/:token` tenant-API redemption/revocation.
- **Required Fix:** Add bounded regressions for mid-stream `Read` revocation on `/r/:token` and the listed tenant-API branches.

### Confirmed Solid Within Scope
- Key type/tenant/revocation/expiry/Personal-Key separation (`asset_grant_api_policy.go:26-42`).
- API principal identity modes (`asset_grant_api_policy.go:43-72` vs `middleware/auth.go:681-729`).
- Rebuilt live `TenantAPIKeyScope` discarding overstated `FullAccess` and aligning `TenantRoleViewer`/`TenantRoleOwner` (`asset_grant_api_policy.go:73-98`, `asset_grant_owner_policy.go:38-47`).
- `routes_knowledge.go:218-226` read/download parity without imposing blanket `full_access`-only download (`asset_grant_api_policy.go:77-87, 114-121`, `asset_grant_authority.go:296-302`, `asset_grant_revalidation.go:226`), plus fail-closed `DocumentReadPolicy` when enabled.
- Exact API key session isolation via `SessionOwnerIDFromContext`, `IsAPISessionOwnerID`, `loadSessionForRead`, and `session.UserID == wanted` (`asset_grant_api_policy.go:140-190`).
- Current resource/source/content checks and Web/Personal MCP preservation (`asset_grant_revalidation.go:107-122, 222-254, 517-556`).
- `4a86b83dc` fixture ID isolation (`102`/`103`, distinct 64-char `KeyHash`, preserving Personal Key `id=1`).
- `e7d289b2d` post-row-lock `now = time.Now().UTC()` expiry check (`resource_integrity.go:57-62`).

---

## Part 2: New PostgreSQL H2 Repository Tests (`ea22eca82`)

- **File:** `internal/application/repository/resource_integrity_postgres_test.go`
- **DSN & Isolation:** Uses `KNOWHUB_ASSET_JOURNAL_TEST_DSN` only (skips honestly when unset; enforces `postgres` scheme and `/asset_journal_test` path). Creates a unique per-test synthetic schema (`resource_integrity_<uuidhex>`), sets connection `search_path=<schema>` and `TimeZone=UTC`, verifies `current_schema() == schema`, closes the pooled DB connections first via LIFO `t.Cleanup`, and drops only that synthetic schema (`DROP SCHEMA <schema> CASCADE`).
- **Migration Scope Statement:** Full application migrations are intentionally not applied. Inside each synthetic schema, the fixture creates minimal stub `knowledges` and `chunks` tables (solely so the sibling triggers in `003069` attach cleanly without modifying the versioned SQL), then executes the unmodified versioned `migrations/versioned/000069_resource_registry.up.sql` and `migrations/versioned/003069_knowledge_asset_retention.up.sql`, and asserts via `pg_catalog.pg_trigger` that `knowledge_asset_resource_guard` is enabled on `resources`.
- **Tests Implemented (all matched by native selector `TestInitializeLegacyContentHash`):**
  1. `TestInitializeLegacyContentHashConcurrentCASPostgres`:
     - `single_and_matching_concurrent_winners` (6 concurrent goroutines with identical hash/size -> 1 `updated=true`, 5 `updated=false`, 0 errors)
     - `conflicting_concurrent_writers` (5 concurrent goroutines with competing hashes/sizes -> 1 winner, matching losers `(false, nil)`, all mismatched writers `ErrLegacyResourceHashConflict`, plus post-winner overwrite rejection)
  2. `TestInitializeLegacyContentHashNullBackendPostgres`:
     - `sql_null_backend_matches_empty_expected` (real SQL `storage_backend_id IS NULL`, verifies CAS succeeds, matching loser returns `(false, nil)`, and SQL `NULL` is preserved)
     - `null_to_non_null_backend_drift_rejected`
     - `non_null_to_null_backend_drift_rejected`
  3. `TestInitializeLegacyContentHashExactFutureExpiryDriftPostgres`:
     - `exact_future_expiry_succeeds`
     - `future_to_later_future`, `future_to_subsecond_future_drift`, `future_cleared_to_null`, `null_changed_to_future`
  4. `TestInitializeLegacyContentHashProtectedExclusionAnd003069GuardPostgres`:
     - `knowledge_owner_excluded`
     - `knowledge_asset_excluded_and_003069_trigger_enforces_retention` (verifies CAS returns `ErrLegacyResourceHashConflict` AND proves the real unmodified `003069` trigger raises `knowledge asset resource is retained` on direct `UPDATE` and `DELETE`)
     - `non_retained_message_resource_passes_under_003069_trigger`
  5. `TestInitializeLegacyContentHashRowLockExpiryWaitPostgres`:
     - Seeds a temporary resource with `expires_at = now + 2s`; locks the exact row via `SELECT id FROM resources WHERE id = ? FOR UPDATE` on a separate transaction (`holderPID`) before expiry; starts `InitializeLegacyContentHash` in a goroutine; polls `pg_catalog.pg_stat_activity` + `pg_catalog.pg_blocking_pids(pid)` to assert the CAS backend is actively waiting on `holderPID`'s row lock **strictly before `expires_at`**; holds across `expires_at`, releases via `Rollback()`, and asserts `(false, ErrLegacyResourceHashConflict)` with `content_hash == ""` and `size == 0`.

---

## Checks Performed & `NOT_RUN` Limits

- **PASS:** `gofmt -d internal/application/repository/resource_integrity_postgres_test.go` (exit 0, no diff)
- **PASS:** `gofumpt -d internal/application/repository/resource_integrity_postgres_test.go` (exit 0, no diff)
- **PASS:** 120-column line-length check (`tab-width=4`, matching `.golangci.yml`) (0 violations)
- **PASS:** `go vet ./internal/application/repository` using local Go 1.26.0 (`GOTOOLCHAIN=local`, exit 0)
- **`NOT_RUN`:**
  - `golangci-lint` (not installed locally)
  - Runtime PostgreSQL execution of `TestInitializeLegacyContentHash*Postgres` (`KNOWHUB_ASSET_JOURNAL_TEST_DSN` not provided locally; Coordinator-owned isolated Linux/PostgreSQL container execution required)
  - Runtime execution of `4a86b83dc` / `174c1848a` / `54bf1f8bd` API credential and router grant tests (Windows mingw cannot link `pg_query_go` CGo symbols; Coordinator-owned native Linux container execution + `-race` + build required)
  - Full P0 approval is NOT granted.
