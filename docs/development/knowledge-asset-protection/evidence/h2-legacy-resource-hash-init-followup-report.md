# H2 Legacy Empty-Hash Review Follow-Up Report (R-H2-1 & R-H2-2)

- **Task ID**: `task_52fa3a2872bb`
- **Dispatch ID**: `ctx_a5a6219eb8ef`
- **Worker Orca Session ID**: `orca_session_id:fd789ca6-80f9-49c8-8899-6a38b3c62f10`
- **Model**: `UNKNOWN` (no verified safe runtime model metadata inspected)
- **Worktree / Branch**: `E:/AIData/orca/WeKnora/codex-restored-generation` / `suoak/codex-restored-generation`
- **Preserved Prior H2 Commits**:
  1. `dd6458e648962e5d9fefa2e5376fc0a81ab353f5`
  2. `11f852fc021383bc475f7f532655f2eaffd478a9`
- **New Fix Commit**: `5aec4187b45ab8633f847696b8675220c6a842c8` — `fix(resources): require pinned/legacy-alias backend provenance and exact expires_at in H2 CAS`
- **Working Tree Status**: Clean (`nothing to commit, working tree clean`; no push, no deployments, no DB/queue/host operations)

---

## 1. Bounded Fixes Applied

### R-H2-1 — Strict Original-Backend Provenance Before Physical Hash I/O
- **`internal/application/service/file/resource_integrity_bootstrap.go`**:
  - Tightened `matchesExactResourceBackend` to always require `s.inner` to be a `*backendScopedFileService` with a non-dummy, provider-compatible concrete driver:
    - When `resource.StorageBackendID != ""`: requires `backend.backendID == resource.StorageBackendID`.
    - When `resource.StorageBackendID == ""`: requires an explicitly verified legacy alias (`s.legacyAliasBackendID == backend.backendID && s.legacyAliasProvider == provider`).
    - Any unscoped or process-default `FileService` (including direct `defaultSvc.GetFileURL(resourceRef)`) now fails closed with `ErrLegacyResourceBackendMismatch` before any physical I/O.
  - Preserved already-hashed (`resource.ContentHash != ""`) direct `defaultSvc.GetFileURL` behavior unchanged.
- **`internal/storageurl/resolver.go`**:
  - Removed the mutable `ownerTenant.StorageEngineConfig` fallback (`hasExplicitProviderConfig` + `NewFileServiceFromStorageConfig`) for empty-hash, empty-`StorageBackendID` resources.
  - When `resource.ContentHash == ""` and `resource.StorageBackendID == ""`, `resolveExactEmptyHashResourceService` now requires `r.storageResolver != nil` and an active, tenant-matched, provider-matched `backend.LegacyAlias == true` record; otherwise returns `nil` (fail closed).
  - Preserved exact non-default `StorageBackendID`, verified `LegacyAlias`, and already-hashed cross-tenant/shared/private resolution paths.

### R-H2-2 — Exact Expected `expires_at` Predicate on Winning Repository CAS
- **`internal/application/repository/resource_integrity.go`**:
  - Inside `InitializeLegacyContentHash`'s transaction, acquires a row lock (`SELECT ... FROM resources WHERE id = ? FOR UPDATE`) and checks `sameOptionalTime(expected.ExpiresAt, current.ExpiresAt)` before running the CAS `UPDATE`, rejecting any drift between two future timestamps (as well as `NULL <-> non-NULL` drift) with `ErrLegacyResourceHashConflict`.
  - Adds `AND expires_at IS NOT NULL AND expires_at = ? AND expires_at > ?` on PostgreSQL (with `expected.ExpiresAt.UTC(), now`) and verifies `sameOptionalTime(expected.ExpiresAt, after.ExpiresAt)` post-update inside the SQLite write-locked transaction so the winning CAS cannot mutate a row whose expiry changed after snapshot.
  - All existing identity, owner, state, deleted, size, `content_hash = ''`, and `003069` `knowledge`/`knowledge_asset` exclusion guards remain unchanged.

### Regression Tests Added
- **`internal/application/repository/resource_integrity_test.go`**: Added `expires_at_drifted_between_future_timestamps`, `expires_at_cleared_to_null`, and `expires_at_added_from_null` cases to `TestInitializeLegacyContentHashRejectsDriftDeletedExpiredAndSizeMismatch`.
- **`internal/application/service/file/resource_integrity_bootstrap_test.go`**: Added `direct_unscoped_default_rejected_for_empty_backend_id` (both bare `*localFileService` and unscoped stub fail before I/O while already-hashed normal resources still succeed on direct `defaultSvc`).
- **`internal/storageurl/resolver_test.go`**: Added `rejects_changed_owner_storage_engine_config_same_size_different_bytes` proving mutable `ownerTenant.StorageEngineConfig.Local` with same-size different bytes fails closed with no read/CAS/token.
- **`internal/application/service/resource_integrity_bootstrap_test.go`**: Added `TestLegacyWebResourceHashInitRejectsDirectDefaultAndChangedOwnerConfig` covering direct `defaultSvc` empty-ID fail-closed (no read/CAS/token), changed owner `StorageEngineConfig` with same-size different bytes fail-closed (no read/CAS/token), verified `LegacyAlias` initialization + pinned `/r/:token` redemption, and already-hashed direct `defaultSvc` preservation.

---

## 2. Executed Commands & Verification Results

Local cached Go toolchain (`GOTOOLCHAIN=local`, `go1.26.0` at `C:\Users\admin\go\pkg\mod\golang.org\toolchain@v0.0.1-go1.26.0.windows-amd64\bin\go.exe`, `CGO_LDFLAGS=-lssp`):

| Command | Result |
|---|---|
| `gofmt -l` + 120-column (`tab-width=4`) check on all 7 modified files | `PASS` (`long_lines=0`, `unformatted=0`) |
| `go vet ./internal/types/interfaces ./internal/application/repository ./internal/application/service/file ./internal/storageurl ./internal/application/service` | `PASS` (exit 0, including all service test files) |
| `go build ./internal/types/interfaces ./internal/application/repository ./internal/application/service/file ./internal/storageurl ./internal/application/service` | `PASS` (exit 0) |
| `go test -count=1 -v ./internal/application/service/file -run "TestAsset|TestResourceCatalog|TestHashLegacyResource"` | `PASS` (all existing CF-1 + `resource_integrity` + `direct_unscoped_default_rejected_for_empty_backend_id` + `unverified_default_backend_rejected_for_empty_backend_id` cases) |
| `go test -count=1 -v ./internal/storageurl -run "TestFileServiceResolver|TestRewriter|TestNewRequestRewriter"` | `PASS` (`2.397s`, including `rejects_changed_owner_storage_engine_config_same_size_different_bytes`, verified legacy alias, and exact non-default backend) |
| `go test -count=1 -v ./internal/application/repository -run "TestInitializeLegacyContentHash|TestAssetResource|TestDocumentResource"` | `PASS` (`2.641s`, including `expires_at_drifted_between_future_timestamps`, `expires_at_cleared_to_null`, `expires_at_added_from_null`, SQLite `003069` trigger, and concurrent CAS) |

---

## 3. NOT_RUN Limits

- **`NOT_RUN` — Windows `internal/application/service` and `internal/router` test binaries**: Not linked/executed on Windows due to the known DuckDB `-lrstrtmgr` link issue; `internal/application/service` (including `resource_integrity_bootstrap_test.go`) passed `go vet` and non-test `go build`.
- **`NOT_RUN` — Linux/PostgreSQL/full application test suite**: Still required and owned by Coordinator Codex before integration.
