# Bounded Resource-Authority Review: `CopyFile` & Legacy Empty-Hash (`H2`) Path at `621ec78a4`

- **Pinned Committed SHA**: `621ec78a4bc3e453242bb90769b8b7fdfca14281` (with prior fix commit `5b04770c6e0ddd9a3e3e37a90322e18be9680c5c`)
- **Repository**: `E:/AIData/orca/WeKnora/企业知识资产删除保护` (read-only `git show` / `git grep` inspection only; uncommitted state ignored)
- **Reviewer Role / Model**: Read-only Antigravity architecture worker / Model: `UNKNOWN` (no safe runtime metadata available)
- **Test Execution by This Worker**: `NOT_RUN` (no builds, tests, containers, DB, or queue operations executed)
- **Coordinator-Reported External Evidence (not personally executed)**: Unified Linux run at `621ec` reported `419 PASS / 0 FAIL / 0 SKIP` and native build `PASS`; `ec72` deployed uniformly with Schema `3072` and four fresh-format REST upload/parse/delete/restore/Hash acceptance `PASS`; `H1` active-tenant finding closed at source (`a1dd9bb88` / `a2d324097` / `router/files.go:295`). This bounded review is **not** full P0 approval.

---

## 1. Review of `CopyFile` Changes (`5b04770c6` / `621ec78a4`)

### Inspected Code (`internal/application/service/file/resource_catalog.go:241-298`)

- `5b04770c6` replaces the placeholder `s.register(ctx, copied, tenantID, filepath.Base(physical), 0, false, "")` with:
  1. Pre-copy source asset visibility check (`s.checkAssetRead(ctx, filePath)`, line 243) and catalog resolution (`s.resolve(ctx, filePath)`, line 246).
  2. Physical copy via `s.inner.CopyFile(ctx, physical, tenantID, knowledgeID)` (line 250).
  3. Post-copy destination verification: opens `copied` via `s.inner.GetFile(ctx, copied)` (line 261), streams bytes through `sha256.New()` via `io.Copy(digest, reader)` (line 267), checks both `readErr` and `closeErr := reader.Close()` (lines 268-276).
  4. Error cleanup (`cleanupCopy`, lines 256-260): deletes `copied` only when `copied != physical`, preserving a shared/no-op source path.
  5. Post-copy source-read revalidation (`s.checkAssetRead(ctx, filePath)`, line 277) before calling `s.register(ctx, copied, tenantID, filepath.Base(physical), size, false, hex.EncodeToString(digest.Sum(nil)))` (lines 281-282) and optional `s.catalog.Bind(..., types.ResourceOwnerKnowledge, knowledgeID, types.ResourceRelationSourceFile)` (lines 286-292).
- `621ec78a4` only wraps long lines in `SaveFile` (lines 113-120) and `CopyFile` (lines 281-288) for lint compliance; logic is identical to `5b04770c6`.
- Focused tests added in `5b04770c6`: `TestAssetCopiedFileRecordsActualDestinationHashAndSize` (`resource_catalog_test.go:130-140`) and `TestAssetCopyVerificationFailureNeverDeletesSharedSource` (`resource_catalog_test.go:156-173`).

### Concrete Safety & Compatibility Findings

1. **Destination Hash & Size Integrity (PASS — Fixed)**:
   - Computing SHA-256 and byte `size` directly from `s.inner.GetFile(ctx, copied)` guarantees the registered `resources.content_hash` and `resources.size` reflect the actual copied destination object, independent of absent or legacy empty source hashes.
2. **Finding CF-1 (Medium — Cleanup Asymmetry When `copied == physical` on `register` / `Bind` Failure)**:
   - `cleanupCopy` (`resource_catalog.go:256-260`) guards `if copied != physical`, but:
     - `s.register` (`resource_catalog.go:80-83`) unconditionally executes `_ = s.inner.DeleteFile(ctx, physical)` (here `copied`) if `s.catalog.Register` fails.
     - If `knowledgeID != ""` and `s.catalog.Bind` fails (`resource_catalog.go:289`), `CopyFile` calls `_ = s.DeleteFile(ctx, ref)` without checking `copied != physical`. Moreover, if `copied == physical` already existed in `resources` under `(tenantID, locationHash)`, `resourceCatalog.Register` (`internal/application/service/resource.go:120-122`) returns the **existing** `ref`, so `Bind` failure could invoke `DeleteFile` against that pre-existing handle (for retained `knowledge_asset` bindings `DeleteAssetResource` rejects deletion, but non-retained rows could be deleted).
   - Under real storage drivers (`minio.go`, `s3.go`, `cos.go`, `oss.go`, `obs.go`, `tos.go`, `ks3.go`), destination keys use `uuid.New().String()`, so `copied != physical`. However, `DummyFileService.CopyFile` (`dummy.go:54-57`) intentionally returns `srcPath` unchanged (`DeleteFile` on `DummyFileService` is a no-op at `dummy.go:43-45`), and `localFileService.CopyFile` (`local.go:188-189`) names the destination with `time.Now().UnixNano()` and `os.Create(dstPath)` (no UUID), creating a slight collision/overwrite risk under sub-nanosecond concurrent copies to the same `(tenantID, knowledgeID)`.
3. **Finding CF-2 (Low — Residual Source Revalidation Scope & Narrow Pre-Bind Window)**:
   - Running `s.checkAssetRead(ctx, filePath)` at both line 243 and line 277 closes the window where a document is trashed while `s.inner.CopyFile` or destination hashing is in flight. A narrow non-transactional window remains between line 277 and `s.register`/`s.catalog.Bind` (lines 281-288).
   - Note that `CheckAssetResourceRead` (`internal/application/repository/asset_resources.go:87-135`) only inspects `b.owner_type IN ('knowledge','knowledge_asset')`; it does not authorize `message` / `temporary_document` / unbound raw paths, and `s.resolve` (`service/resource.go:188-197`) does not enforce source-tenant equality against target `tenantID`. Callers remain responsible for read authorization before calling `CopyFile`.
4. **Finding CF-3 (Low/Medium — Operational Double-Transfer & `local.go` Close-Error Handling)**:
   - On object-storage drivers (`minio`/`s3`/`cos`/`oss`/`obs`/`tos`/`ks3`), `CopyFile` executes a server-side `CopyObject` and then streams the entire copied object back through `s.inner.GetFile` into the application process to hash it. Memory stays O(1) via `io.Copy`, but network egress/latency doubles and `GetFile` shares caller `ctx` without a dedicated transfer wrapper.
   - In `local.go:199-203`, `defer dst.Close()` ignores close/flush errors before `resourceCatalogFileService.CopyFile` immediately re-opens `copied` via `GetFile`.
5. **Compatibility Note**:
   - `git grep -n "\.CopyFile(" 621ec78a4` shows no production callers in `internal/` outside `backendScopedFileService.CopyFile` (`backend_scoped.go:120`), `resourceCatalogFileService.CopyFile` (`resource_catalog.go:250`), and unit tests. The interface contract remains backward-compatible for `resource://`, raw paths, and `DummyFileService`.

---

## 2. Delta Check (`1d4c2da88..621ec78a4`) on Resource Grants

Verified committed diffs through `621ec78a4`:
- `requireActiveGrantTenants` (`asset_grant_owner_policy.go:16-33`), wired into `IssueGrantAuthority` (`asset_grant_authority.go:46`) and `RevalidateIssuedGrant` (`asset_grant_revalidation.go:65`), plus `tenant.Status != "active"` in `/r/:token` (`router/files.go:295`), ensures both issuer and resource workspaces remain `active` and non-deleted across issuance and redemption (`H1` closed).
- `webGrantOwnerAllowed` (`asset_grant_owner_policy.go:109-150`), `grantBindingOperation` (`asset_grant_authority.go:363-372`), `RevalidateIssuedGrantContext` (`asset_grant_owner_policy.go:38-64`), `ResolveAccessGrantContext` (`service/resource.go:548-585`), `/r/:token` context propagation (`router/files.go:293-336`), `GetFileURL` no-fallback (`resource_catalog.go:182-202`), and `SaveFile` pre-storage hashing (`resource_catalog.go:96-114`) introduce no new privilege bypass or Web/session read regression in the inspected files.
- **Explicitly Open / Out of Scope**: `R4` machine policy (Claude's lane; note `revalidateMachineIssuer` at `asset_grant_revalidation.go:244-246` still does not pin/compare `ContentHash` on non-knowledge bindings), legacy `/api/v1/files/presigned` HMAC (`R5`), and unregistered raw `/files` paths.

---

## 3. Smallest Viable Safe Path for Historical Active `message` / `temporary_document` Resources with Empty `resources.content_hash` (`H2`)

### Root Cause Confirmed in Source

- `resources.content_hash` defaults to `''` (`migrations/versioned/000069_resource_registry.up.sql:13`). Historical active rows created before `SaveBytes` / `SaveFile` / `CopyFile` began populating `ContentHash` have `content_hash = ""`.
- `issueWebAuthority` (`asset_grant_authority.go:246`) and `revalidateWebIssuer` (`asset_grant_revalidation.go:182`) reject `ResourceOwnerMessage` and `ResourceOwnerTemporaryDocument` whenever `resource.ContentHash == ""` or `resource.ContentHash != grant.ContentHash`.
  - Direct authenticated read handlers (`temporary_document.go:275,424`, `handler/session/artifact_download.go:224`) call `GetFile`, which still works.
  - Capability URL minting (`GetFileURL` -> `CreateAccessGrant` via `storageurl.Rewriter` or `/api/v1/files/presigned-preview`) fails with `ErrForbidden`.
- (By contrast, `ResourceOwnerKnowledge` Web grants derive `fact.Versions.Content` from `doc.UpdatedAt`, `doc.FileHash`, `doc.EmbeddingModelID`, `kb.EmbeddingModelID` at `asset_resource_access.go:298`, so they are not blocked here.)

### Constraints & Traps Observed in Existing Schema/Triggers

1. **Do NOT serve unpinned tokens**: `issueWebAuthority` (`asset_grant_authority.go:246`) and `revalidateWebIssuer` (`asset_grant_revalidation.go:182`) must keep rejecting `resource.ContentHash == ""`.
2. **DB Retention Trigger Constraint (`003069_knowledge_asset_retention.up.sql`)**:
   - PostgreSQL `protect_knowledge_asset_resource` (lines 79-88) and SQLite `knowledge_asset_resource_update` (lines 172-179) abort any `UPDATE resources` that modifies `content_hash` or `size` if `EXISTS (SELECT 1 FROM resource_bindings b WHERE b.resource_id = OLD.id AND b.owner_type = 'knowledge_asset')`.
   - Any lazy backfill **must** exclude resources bound to `'knowledge'` or `'knowledge_asset'` (`NOT EXISTS` check), avoiding both trigger aborts and invalidating knowledge-bound `machineGrantContentHash` (`asset_grant_revalidation.go:564`).
3. **Storage Backend Resolution Trap**:
   - `resourceCatalog` (`service/resource.go:31-39`) has only `repo`, `authority`, and `revalidator` — no `FileService` or `StorageBackendResolver`.
   - Crucially, `storageurl/resolver.go:63-66` returns `r.defaultSvc` (the process-env backend from `container.go:1277`) for any `resource://` handle, and `router/files.go:715-729` resolves `parseStorageTarget("resource://...")` to `("", "")` (tenant default backend). If a historical resource carries `resource.StorageBackendID != ""` or lives on a non-default tenant backend, `r.defaultSvc.GetFile` cannot read its physical bytes.

### Viable Design: Authorization-First, CAS-Guarded Lazy Integrity Initialization

Lazy initialization is **viable and minimal** only if it executes **after** proving current Web owner/session authorization and **before** minting the grant, using the resource's exact physical backend:

1. **Phase 1 — Pre-Read Gate (Fail Closed Before Any Storage I/O)**:
   - Only trigger on authorized Web grant issuance (`PrincipalWebUser`) when `resource.State == types.ResourceStateActive`, `!resource.DeletedAt.Valid`, `resource.ContentHash == ""`, `resource.Provider != "dummy"`, and `resource.StorageBackendID`/physical path matches a resolvable non-dummy backend.
   - Require live active issuer & owner tenants (`requireActiveGrantTenants`), active user/member (`issueWebAuthority` checks), exact live `ResourceOwnerMessage` or unexpired `ResourceOwnerTemporaryDocument` ownership (`webGrantOwnerAllowed` + `denyIfReferenceDetached`, which enforces `messages.deleted_at IS NULL`, `temporary_documents.deleted_at IS NULL AND status IN ('uploaded','processing','ready') AND expires_at > now`, and `loadSessionForRead`), **and** `NOT EXISTS (SELECT 1 FROM resource_bindings WHERE resource_id = ? AND owner_type IN ('knowledge','knowledge_asset'))`.
2. **Phase 2 — Physical Read & Size Sanity Check**:
   - Resolve the exact physical `FileService` for `(ownerTenant, resource.StorageBackendID, provider)` (mirroring `router/files.go:294-309` via `StorageBackendResolver.ResolveFileService`, not global `r.defaultSvc`).
   - Stream `resource.PhysicalPath` through `sha256.New()`, computing `(digestHex, readSize)`.
   - If `resource.Size > 0 && readSize != resource.Size`, fail closed without updating `resources`.
3. **Phase 3 — Post-Read Revalidation & Atomic CAS Update**:
   - Re-verify caller/owner/session authorization and `ctx.Err() == nil`, then execute an atomic conditional update in `ResourceRepository`:
     ```sql
     UPDATE resources
     SET content_hash = ?,
         size = CASE WHEN size = 0 THEN ? ELSE size END,
         updated_at = ?
     WHERE id = ? AND tenant_id = ? AND state = 'active' AND deleted_at IS NULL
       AND content_hash = '' AND (size = 0 OR size = ?)
       AND NOT EXISTS (
         SELECT 1 FROM resource_bindings b
         WHERE b.resource_id = resources.id
           AND b.owner_type IN ('knowledge', 'knowledge_asset')
       )
     ```
   - If `RowsAffected == 0`, re-read `resources` (`GetByID`): only proceed if `fresh.State == 'active' && !fresh.DeletedAt.Valid && fresh.ContentHash == digestHex`; otherwise fail closed (never overwrite a populated hash or resurrect deleted/expired rows).
4. **Phase 4 — Normal Grant Minting**:
   - Re-run `CreateAccessGrant` / `IssueGrantAuthority` against the newly persisted `ContentHash`; existing `resource.ContentHash == ""` and `resource.ContentHash != grant.ContentHash` guards stay intact.

### Exact Insertion Points

1. **`internal/application/repository/resource.go` & `internal/types/interfaces/resource.go`**:
   - Add a narrow conditional method on `ResourceRepository` (e.g., `SetInitialContentHashIfEmpty(ctx, tenantID, resourceID, contentHash string, size int64) (bool, error)`) executing the CAS SQL above (with the `NOT EXISTS` knowledge/knowledge_asset exclusion and `state='active' AND deleted_at IS NULL`).
2. **`internal/application/service/asset_grant_authority.go` + `internal/application/service/resource.go`**:
   - Add an authorization preflight + lazy-init orchestration method on `AssetResourceAccessLoader` / `resourceCatalog` (or pass a scoped byte-hasher callback from the file/storage layer into `resourceCatalog`) so that ONLY after `issueWebAuthority` validates `PrincipalWebUser`, active tenants, active member, `webGrantOwnerAllowed`, `denyIfReferenceDetached`, and absence of `knowledge`/`knowledge_asset` bindings does it invoke the physical hasher callback, re-verify owner/session liveness, call `SetInitialContentHashIfEmpty`, and re-resolve `resource` before returning `access.GrantAuthority` with the pinned `ContentHash`.
3. **`internal/application/service/file/resource_catalog.go` (`GetFileURL`, lines 182-202) & `internal/storageurl/resolver.go` (`ResolveFileService`, lines 63-66) / `internal/router/files.go` (`lines 715-729`)**:
   - `resourceCatalogFileService.GetFileURL` supplies the physical reader (`s.inner.GetFile` or `storageResolver`-resolved backend) for that resource's `StorageBackendID` when `resourceCatalog` requests lazy initialization.
   - **Required fix if `resource.StorageBackendID != ""` or multi-backend tenants exist**: In `storageurl/resolver.go:63-66`, `r.defaultSvc` cannot read tenant-specific `StorageBackend` objects for `resource://` handles unless either `storageurl.FileServiceResolver` / `resourceCatalog` / `StorageBackendService` resolves `(resource.TenantID, resource.StorageBackendID, provider)` (as `router/files.go:294-309` already does in `/r/:token`), or `resourceCatalogFileService` delegates backend resolution via an optional `StorageBackendResolver` when `resource.StorageBackendID != ""`.

---

## 4. Minimal Focused Tests Needed (When Implemented)

1. Historical active `message` and unexpired `temporary_document` with `content_hash = ''`: authorized session owner `GetFileURL` lazily populates exact `content_hash` (and `size` when `0`), mints `/r/:token`, and `/r/:token` succeeds and stops resolving if bytes/hash or session/message/tempdoc expiry later change.
2. Non-owner / revoked member / inactive tenant / deleted message / expired or deleted `temporary_document` / detached reference: `GetFileURL` fails closed (`403`/`ErrForbidden`) and **never** reads storage or populates `resources.content_hash`.
3. `003069` trigger safety & `size` mismatch safety: resource shared with `knowledge`/`knowledge_asset` binding is excluded from mutation; physical byte length mismatch against non-zero `resource.Size` fails closed without writing `content_hash`; concurrent readers satisfy CAS without overwriting non-empty hashes.
4. Multi-backend (`StorageBackendID != ""` / `backend://`) historical `message` / `temporary_document` resource via `storageurl.Rewriter`: verifies physical bytes are read from `resource.StorageBackendID` rather than process-env `defaultSvc`.
