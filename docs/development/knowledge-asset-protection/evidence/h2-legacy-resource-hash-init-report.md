# H2 Legacy Active Web Message / Temporary-Document Empty-Hash Compatibility Repair Report

- **Task ID**: `task_116d31433121`
- **Dispatch ID**: `ctx_ba01b7965b5e`
- **Worker Orca Session ID**: `orca_session_id:fd789ca6-80f9-49c8-8899-6a38b3c62f10`
- **Model**: `UNKNOWN` (no verified safe runtime model metadata inspected)
- **Worktree / Branch**: `E:/AIData/orca/WeKnora/codex-restored-generation` / `suoak/codex-restored-generation`
- **Prior Clean HEAD**: `e15dba8bd027640679f4435c19db7192605fb024`
- **Fast-Forward Base**: `58f71ca2c3c3fbccd3b73abbaff9ecb30acb5833` (`git merge --ff-only`, preserving CF-1 fix)
- **Resulting Commits**:
  1. `dd6458e648962e5d9fefa2e5376fc0a81ab353f5` — `fix(resources): lazily initialize empty legacy Web message/tempdoc hashes via exact backend CAS`
  2. `11f852fc021383bc475f7f532655f2eaffd478a9` — `test(resources): cover H2 legacy Web hash bootstrap, CAS races, and exact backend routing`
- **Working Tree Status**: Clean (`nothing to commit, working tree clean`; no push, no deployments, no test-host or DB mutations)

---

## 1. Summary of Changes & Ownership Boundary

All changes are confined strictly to owned files; no Claude-owned (`asset_grant_authority.go`, `asset_grant_revalidation.go`, `asset_grant_owner_policy.go`, `asset_grant_api_credential_test.go`) or Coordinator-owned (`router/files.go`, `service/tenant.go`, `repository/asset_resources.go`, `service/resource.go`, `repository/resource.go`, ops scripts, `STATUS.md`/evidence) files were modified. Existing empty-hash deny checks in `IssueGrantAuthority` and `RevalidateIssuedGrant` remain untouched.

### Modified Files
1. `internal/types/interfaces/resource.go` — Added narrow optional extensions (`LegacyResourceHashInit`, `ResourceIntegrityRepository`, `ResourceContentHasher`, `LegacyResourceGrantCatalog`) without expanding `ResourceRepository` or `ResourceCatalog`.
2. `internal/application/service/file/resource_catalog.go` — Wired `GetFileURL` to invoke optional `createAccessGrant` bootstrap helper before grant issuance (preserving normal pre-hashed path and CF-1 `copied != physical` fix) and added optional verified-legacy-alias marker fields.
3. `internal/storageurl/resolver.go` — Routed `resource://` handles through catalog metadata when `defaultSvc` exposes `ResourceCatalog()`:
   - Fails closed (`nil`) on lookup errors or unknown handles (no silent fallback to `defaultSvc`).
   - Preserves `defaultSvc` for already-hashed resources (`ContentHash != ""`), keeping ordinary and cross-workspace shared/private access intact.
   - For empty-hash resources (`ContentHash == ""`), resolves the resource's exact stored `(TenantID, StorageBackendID, Provider)` via `ResolveBackend` + `ResolveFileService`, rejecting dummy, disabled, mismatched, or unresolved backends, and for empty `StorageBackendID` accepts only a verified `LegacyAlias` backend or explicit owner `StorageEngineConfig` (never process default or changed non-alias tenant default).
   - Also fails closed on explicit `storage://<backendID>/...` backend lookup errors instead of falling back to `defaultSvc`.

### Created Files
4. `internal/application/repository/resource_integrity.go` — Implemented `(*resourceRepository).InitializeLegacyContentHash` with atomic SQL CAS (`state='active'`, `deleted_at IS NULL`, `(expires_at IS NULL OR expires_at > ?)`, `COALESCE(storage_backend_id, '') = ?`, unchanged canonical identity/provider/path/location_hash/lifecycle/size, `content_hash = ''`, `NOT EXISTS` `knowledge`/`knowledge_asset` bindings, `EXISTS` exact `(ownerType, ownerID)` binding). On `RowsAffected == 0`, accepts a concurrent winner only when reloaded exact identity, hash, size, active/unexpired state, non-protected bindings, and live owner binding all match; fails closed with `ErrLegacyResourceHashConflict` otherwise.
5. `internal/application/service/asset_resource_integrity.go` — Implemented `(*AssetResourceAccessLoader).AuthorizeLegacyContentHashInit` using `freshGrantPolicyContext`, `requireActiveGrantTenants`, `withWebGrantIdentity`, `loadResourceOwnerBindings`, `grantBindingOperation`, `liveAssetCredential`, `webGrantOwnerAllowed`, and `denyIfReferenceDetached`. Proves live Web human account, active issuer/owner workspaces, live membership, live Personal Key policy (if keyed), exact live `message`/`temporary_document` owner/session/reference, and zero `knowledge`/`knowledge_asset` bindings. Rejects all non-Web machine principals, dummy/invalid/expired/deleted resources, and cached request snapshots.
6. `internal/application/service/resource_integrity_bootstrap.go` — Implemented `(*resourceCatalog).InitializeLegacyContentHash` (pre-read auth -> trusted exact-backend hasher -> digest/size/ctx validation -> post-read auth -> CAS) and `(*resourceCatalog).CreateAccessGrantWithLegacyHashInit` (fast-path for already-hashed resources; guarded H2 bootstrap then ordinary `CreateAccessGrant` replay so revocation during or after read prevents token creation; skips H2 mutation for non-Web machine principals and `knowledge`/`knowledge_asset`-bound resources so existing knowledge grants and R4 machine policy remain unaffected).
7. `internal/application/service/file/resource_integrity_bootstrap.go` — Implemented `ResourceCatalog()`, `WithVerifiedLegacyAlias`, `createAccessGrant`, and `hashLegacyResource` (rejecting dummy drivers/providers, backend ID mismatches, unverified default backends for empty `StorageBackendID`, mismatched concrete drivers, expired/deleted resources, size mismatches, close errors, and mid-read cancellation via `assetIntegrityReader`).
8. `internal/application/repository/resource_integrity_test.go` — Repository CAS tests including nullable `storage_backend_id`, populated hash non-overwrite, real SQLite `003069` retention trigger with `knowledge`/`knowledge_asset` exclusion, identity/state/expiry/size drift rejection, and concurrent CAS goroutine race.
9. `internal/application/service/file/resource_integrity_bootstrap_test.go` — File-layer bootstrap tests for `GetFileURL`, exact backend enforcement, `WithVerifiedLegacyAlias`, dummy rejection, concrete provider mismatch, size mismatch, close error, canceled read, and expired resource rejection.
10. `internal/storageurl/resolver_test.go` — Resolver routing tests for lookup-error fail-closed, already-hashed/cross-tenant preservation, exact non-default backend routing via `Rewriter`, unresolved/disabled/wrong-tenant/wrong-provider/dummy fail-closed, verified legacy alias vs changed non-alias tenant default rejection, and explicit `storage://` lookup failure.
11. `internal/application/service/resource_integrity_bootstrap_test.go` — End-to-end service/catalog/authority/storageurl behavioral tests on formally migrated DB (`newGrantAuthorityFixture` with `EnableAssetLifecycleGuards`) covering authorized `message` and `temporary_document` init + pinned `/r/:token` redemption + revocation, unauthorized callers failing before physical I/O (`reads == 0`, including cached admin role & revoked Personal Key & non-Web machine principals), mid-read revocation (membership, user, Personal Key, session, message, temp doc, added knowledge binding, context cancel), exact non-default backend via `storageurl.Rewriter`, size mismatch, concurrent matching vs conflicting CAS winners, `knowledge`/`knowledge_asset` exclusion, and pre-hashed no-op preservation.

---

## 2. Executed Commands & Verification Results

Local cached Go toolchain used (`GOTOOLCHAIN=local`, no downloads/installs):
`C:\Users\admin\go\pkg\mod\golang.org\toolchain@v0.0.1-go1.26.0.windows-amd64\bin\go.exe` (`go1.26.0`), with `CGO_LDFLAGS=-lssp` for Windows MinGW `pg_query_go` linking on runnable non-DuckDB packages.

| Command | Result |
|---|---|
| `git merge --ff-only 58f71ca2c3c3fbccd3b73abbaff9ecb30acb5833` | `PASS` (fast-forwarded from `e15dba8bd` to `58f71ca2c`) |
| `gofmt -l` + 120-column (`tab-width=4`) line-length check on all 11 owned/created files | `PASS` (`long_lines=0`, `unformatted=0`) |
| `go vet ./internal/types/interfaces ./internal/application/repository ./internal/application/service/file ./internal/storageurl ./internal/application/service` | `PASS` (exit 0; type-checked all files including `resource_integrity_bootstrap_test.go`) |
| `go build ./internal/types/interfaces ./internal/application/repository ./internal/application/service/file ./internal/storageurl ./internal/application/service` | `PASS` (exit 0) |
| `go test -count=1 ./internal/application/service/file -run "TestAsset|TestResourceCatalog|TestHashLegacyResource"` | `PASS` (`2.292s`, including CF-1 `TestAssetCopyRegistrationAndBindFailurePreserveSharedSource` and all `resource_integrity` / `resource_integrity_bootstrap` tests) |
| `go test -count=1 ./internal/storageurl` | `PASS` (`2.037s`, all existing + new `resolver_test.go` cases) |
| `go test -count=1 ./internal/application/repository -run "TestInitializeLegacyContentHash|TestAssetResource|TestDocumentResource"` | `PASS` (`2.861s`, all CAS, SQLite `003069` trigger, and concurrent CAS race tests) |

*(Note: Running the unrelated pre-existing `TestNewOSSClient` / `TestOssEnsureBucket_*` tests in `internal/application/service/file` failed on this Windows host because the local proxy fake-IP DNS resolves `oss-cn-hangzhou.aliyuncs.com` and `example.com` into `198.18.0.0/15`, tripping the SSRF validator; no OSS files were edited.)*

---

## 3. NOT_RUN Limits & Separate Follow-Ups

- **`NOT_RUN` — Windows `internal/application/service` and `internal/router` test binaries**: Not linked/executed on Windows due to the known DuckDB `-lrstrtmgr` MinGW link issue (service test files were statically verified with `go vet` and non-test build with `go build`). Coordinator Codex will independently review and execute the unmodified Linux/PostgreSQL/full application test suite before integration.
- **`NOT_RUN` — Linux/PostgreSQL DB trigger integration, test-host stacks, deployments, queues, or historical data repair**: Not executed by this worker.
- **Separate Out-of-Scope Note (`local.go`)**: Per task scope, `internal/application/service/file/local.go` (`CopyFile` `time.Now().UnixNano()` destination naming and ignored `defer dst.Close()` error from review finding CF-3) was not modified and remains tracked separately.
