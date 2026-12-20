# Independent Read-Only Security and Compatibility Review

- Task: `task_6803f129ff85` / dispatch `ctx_31752693b7b1`
- Target commit: `7d1384808fd66ba1fdc88a4e3f961094d820cdc2`
- Exact base: `58ae9a2d7495a864e8942c13aa7da716c7564b3d`
- Review method: committed-source inspection only, using `git diff` and `git show <target>:<path>` from the current worktree root. No source edits, installs, builds, tests, credentials, browser, DB, or queue operations were performed.
- Runtime status: **NOT_RUN** personally.
- Model: **UNKNOWN** (not externally verifiable in this environment).
- Overall result: **No confirmed production bypass was found within the seven-file diff and its production wiring.** Four source/compatibility concerns are recorded below, each with exploit prerequisites and a bounded fix. This is not full P0 approval.
- Explicit exclusion: the pre-existing unregistered legacy-native-provider URL gap is outside this diff and remains open; it is not reported or fabricated as a finding here.

## Scope confirmed

The exact diff changes seven files:

1. `internal/application/repository/resource_alias.go`
2. `internal/application/repository/resource_alias_test.go`
3. `internal/application/service/file/resource_alias_test.go`
4. `internal/application/service/file/resource_catalog.go`
5. `internal/application/service/resource_alias.go`
6. `internal/application/service/resource_alias_test.go`
7. `internal/types/interfaces/resource.go`

The repository lookup deliberately uses `Unscoped()` so tombstones and foreign-tenant rows remain visible (`internal/application/repository/resource_alias.go:10-24`). It escapes LIKE metacharacters and matches the exact value, the unwrapped inner path, and wrapped `storage://<backend>/<inner>` rows.

## Confirmed production behavior (no bypass found)

- **Expired/deleted/foreign/ambiguous aliases:** `ResolveRegisteredResourceAlias` rejects canonical `resource://` input without alias lookup (`internal/application/service/resource_alias.go:15-18`). It filters exact inner-path and scoped backend matches (`:27-40`), rejects invalid persisted identity (`:41-45`), rejects invalid handle identity (`:46-48`), requires exactly one match (`:51-53`), and rejects inactive, soft-deleted, or expired rows (`:55-58`). It then runs the canonical asset read guard (`:59-61`) and requires an authority (`:62-64`). Foreign tenants are never selected from request metadata; ambiguity fails with `access.ErrForbidden`.
- **Exact backend persistence:** `resolveRead` requires `matchesExactResourceBackend(resource.StorageBackendID, resource.Provider)` before exposing an alias physical path (`internal/application/service/file/resource_catalog.go:153-166`). `matchesExactResourceBackend` requires a pinned backend-scoped service, a known non-dummy provider, an exact backend ID, and only permits an empty backend ID when the service was explicitly verified as a legacy alias (`internal/application/service/file/resource_integrity_bootstrap.go:126-150`). Mismatches return `ErrLegacyResourceBackendMismatch`.
- **GetFile/CopyFile/stream authorization:** `GetFile` checks alias read authority before resolution, resolves with backend pinning, and wraps the reader so authorization is rechecked before and after each `Read`, clearing returned bytes on post-read denial (`internal/application/service/file/resource_catalog.go:169-201`). `CopyFile` checks before resolution, copies through the pinned inner service, hashes the actual copied destination, rechecks before registration, and cleans up non-shared copies on failure (`:263-322`). `GetFileURL` resolves and pins the alias, then mints a canonical `resource://<handle>` grant URL rather than returning a raw native URL (`:203-219`); `/r/:token` redemption revalidates the persisted grant against current stores.
- **Normal canonical and legacy raw compatibility:** canonical `resource://` input skips alias lookup and falls through to `ResolvePath`; unregistered raw paths return no alias rows and retain legacy resolution, including the native URL path for unregistered raw files (`internal/application/service/resource_alias.go:16-25`, `internal/application/service/file/resource_catalog.go:153-166,203-233`, and `internal/application/service/file/resource_alias_test.go`).
- **Relationship/source/role enforcement for web and machine reads:** Web/machine alias reads route through `IssueGrantAuthority` (`internal/application/service/resource_alias.go:65-71`). `grantBindingOperation` selects `ResourceDownload` when the same owner has a `source_file` or `attachment` binding, otherwise `ResourceRead` (`internal/application/service/asset_grant_authority.go:365-376`). `loadFacts` requires Editor for download and Viewer for read-only operations, plus Contributor for own-tenant download (`internal/application/service/asset_resource_access.go:228-241`), and runs knowledge source and document checks (`:252-270`). Persisted grant redemption re-derives owner operation and issuer facts (`internal/application/service/asset_grant_revalidation.go:27-102`).

---

## Concern 1 — Optional extension interfaces fail open instead of failing closed

**Classification:** Source/defense-in-depth concern. **No production exploit path confirmed** because production wiring uses concrete implementations of both extension interfaces.

**Evidence:**
- `internal/application/service/resource_alias.go:19-22`: if `s.repo` does not implement `interfaces.RegisteredResourceAliasRepository`, `ResolveRegisteredResourceAlias` returns `(nil, nil)`.
- `internal/application/service/file/resource_catalog.go:154-166`: if `s.catalog` does not implement `interfaces.RegisteredResourceAliasCatalog`, alias resolution is skipped and `ResolvePath` is used.
- `internal/application/service/file/resource_catalog.go:221-233`: `checkAssetRead` also skips the alias check when the catalog extension is absent.
- Production wiring provides the concrete `repository.NewResourceRepository` and `service.NewResourceCatalog(repo)`, which implement the new extensions (`internal/container/container.go:332,348-361`). Alternate constructors also pass `NewResourceRepository`. Therefore no standard production dependency-injection path was found that omits these interfaces.

**Exploit prerequisites:** A deployment or alternate construction/test harness that injects a custom `ResourceCatalog` wrapper or custom `ResourceRepository` without the new extension interfaces, while registered physical aliases are present. In that configuration, the file decorator silently treats noncanonical locators as raw paths; whether the later optional `CheckAssetResourceRead` guard catches the alias depends on that custom repository's exact-path SQL, and may miss differently wrapped/raw alias forms.

**Bounded minimal fix:** Fail closed at construction or at the alias boundary. In production wiring, assert at startup that the concrete repository and catalog satisfy `RegisteredResourceAliasRepository` and `RegisteredResourceAliasCatalog` and refuse to build otherwise. If the repository extension is unavailable for a noncanonical value, return `access.ErrForbidden` rather than `(nil, nil)` (or require all decorator catalogs to implement the extension). Keep the empty-row “unregistered” result as the compatibility path for raw legacy files.

## Concern 2 — Worker `system_task` alias branch is looser than grant issuance/revalidation

**Classification:** Source/design concern with explicit prerequisites. **No confirmed production exploit** found because the only production setter of `PrincipalSystemTask` handles a fresh unbound temporary CSV and does not enter the persistent branch.

**Evidence:**
- `internal/application/service/resource_alias.go:81-120`: for `PrincipalSystemTask` on a non-temporary resource, the branch bypasses `IssueGrantAuthority` (`:83-85`) and directly checks:
  - an admitted `WithKBTaskWrite` grant whose tenant equals the resource tenant, and an exact principal ID (`:87-90`);
  - active issuer/resource tenants and live task KB (`:92-102`);
  - at least one live knowledge binding in that exact KB (`:103-114`);
  - `types.CheckLegacySourceRead(db, ownerID, kb)` (`:115-117`).
- It uses `l.db.WithContext(ctx)` with the original context (`:92`), not a fresh stripped policy context.
- It does not compare the caller tenant to the task tenant, although the system-task grant issuance path requires `tenantID == caller.TenantID` (`internal/application/service/asset_grant_authority.go:82-91`) and only permits `ResourceLifecycleTemporary` unbound objects (`:92-115`). Grant revalidation applies the same temporary/unbound constraints (`internal/application/service/asset_grant_revalidation.go:259-285`).
- The branch accepts any non-temporary lifecycle and any knowledge-owner relation; it does not require `persistent` explicitly.
- `CheckLegacySourceRead` first checks lifecycle/document source state, then source authority (`internal/types/feishu_legacy_read.go:144-149`). Within source authority, `LocalSourceContentRead(ctx)` enables an early branch that only verifies KB/tenant liveness and records the read (`:189-204`), skipping the managed-source/personal/workspace checks below it.
- Lifecycle generation fencing is enforced only when an `AssetTaskFence` is present (`internal/types/asset_lifecycle_read.go:227-233`). Task middleware installs that fence from payload asset fields, but when those IDs are absent the repository only installs legacy read scope without a generation fence (`internal/application/repository/asset_task.go:38-69`).
- Production reachability checked: the only production `PrincipalSystemTask` assignment is `knowledge_faq_import.go:265-267`, guarded by a matching `TaskKBGrant`; it is used for report generation and `SaveBytes(..., true)` / `GetFileURL` on a new temporary unbound CSV (`:257-325`), which routes through `IssueGrantAuthority` rather than the persistent branch. `ProcessDocument` establishes `WithKBTaskWrite` (`internal/application/service/knowledge_process.go:3916,4183`) but does not set `PrincipalSystemTask`.

**Exploit prerequisites (if future code reaches the branch):** server-side worker code must install both a task KB grant and `PrincipalSystemTask(tenant, kb)` for the resource's tenant/KB, and the target must be a registered non-temporary resource reachable by physical alias with a live knowledge binding in that task KB. To weaken source policy beyond the intended worker scope, the worker context must also carry `LocalSourceContentRead` (not set by task middleware, but mutable if a caller reuses a request context) or lack an applicable lifecycle task fence/stale generation. The worker could then read a persistent original/derived alias under source-check semantics rather than the stricter web/machine download grant path.

**Bounded minimal fix:** In `CheckRegisteredResourceRead`'s worker branch:
1. Require the persisted `persistent` lifecycle explicitly (reject temporary here to route through `issueSystemTaskAuthority`, and reject unknown values).
2. Require the caller tenant to match the task/resource tenant, matching `issueSystemTaskAuthority`.
3. Run policy checks under a fresh context that preserves only the server-issued task KB grant and strips inherited `LocalSourceContentRead`, raw legacy-read markers, portal caches, and other request-carried values.
4. Require an explicit current lifecycle generation/task fence before reading persistent source assets, or load and pin the current generation around the read/recheck.
5. Consider restricting to the expected knowledge-source relation and add regression tests for mismatched caller tenant, inherited local-source marker, and stale/missing fence.

## Concern 3 — Physical alias reads enforce original download policy; confirm compatibility intent

**Classification:** Policy/compatibility concern, not a bypass. The stricter original-file role check appears security-appropriate, but changes behavior for raw physical alias callers.

**Evidence:**
- Alias resolution invokes `IssueGrantAuthority` for web/machine principals (`internal/application/service/resource_alias.go:59-71`).
- `grantBindingOperation` returns `ResourceDownload` for `source_file` and `attachment` owner relations (`internal/application/service/asset_grant_authority.go:365-376`).
- Download policy requires Editor and, for own-tenant download, Contributor (`internal/application/service/asset_resource_access.go:228-241`). Derived-image-only bindings without an original/attachment relation use `ResourceRead` with Viewer.
- Because `GetFile`, `CopyFile`, and `GetFileURL` resolve aliases through this same path (`internal/application/service/file/resource_catalog.go:169-219,263-322`), a Viewer or read-only worker that can still read canonical derived content or parsed text cannot necessarily stream the original physical alias bytes; it must obtain download-grade authority or a grant URL issued under that policy.
- This is stricter than the legacy raw path and is aligned with the existing original-file route comment at `internal/application/service/asset_resource_access.go:229-232`. It is also enforced at `/r/:token` issuance/redemption because URL issuance requires the grant authority.

**Compatibility impact / prerequisites:** Any existing server flow that reads a registered original source file through a raw/scoped alias with only Viewer read authority—for example an internal parsing path carrying a Viewer initiator, or an API route that previously fetched raw bytes after only KB/source checks—will now receive forbidden. That is a visible behavior change even though it is fail-closed.

**Bounded minimal fix:** Confirm and document that physical reads of original/attachment aliases require download-grade policy (recommended for public web/machine bodies and URLs), and add explicit coverage of Viewer denial versus derived-image success. If an internal parsing flow legitimately needs read-only original-byte access, add a dedicated server-side admitted task read path with task grant, fresh context, and lifecycle fence rather than relaxing the web/machine download requirement.

## Concern 4 — KB/message-scoped and presigned raw alias compatibility is incomplete at the access layer

**Classification:** Compatibility/consistency concern; fail-closed behavior found at the storage boundary.

**Evidence:**
- `internal/application/access/files.go:28-54` resolves file references only through `catalog.ResolvePath`; it never consults the new alias extension.
- `ResolveKBFile` calls that resolver, validates a KB-scoped path, and calls `bindings.IsReferencedByKnowledgeBase` with the original reference (`internal/application/access/files.go:73-95`).
- `AuthorizeMessageFile` requires `MessageReferencesFile(message, reference)` on the original reference and resolves via `ResolvePath` (`internal/application/access/files.go:190-262`).
- `resourceCatalog.IsReferencedByKnowledgeBase` and `GetMessageFileBindings` also call `ResolvePath` and, for a noncanonical reference, look up the resource by the location hash of the returned raw path (`internal/application/service/resource.go:215-253`). A raw alias representation that differs from the persisted `physical_path` form (for example an inner `local://...` alias when the persisted row uses `storage://<backend>/...`, or a scoped wrapper whose binding check occurs before alias canonicalization) will not hash-match and is rejected.
- If the access layer does reach the file decorator, the decorator still resolves aliases and enforces alias authority, backend pinning, and current-policy rechecks; ambiguity or wrong backend is rejected at `internal/application/service/resource_alias.go:51-71` and `internal/application/service/file/resource_catalog.go:153-201`. Presigned anonymous requests with a registered alias also fail closed at grant authority because no authenticated principal is present.

**Compatibility impact / prerequisites:** A client using a raw physical alias through `/api/v1/knowledge-bases/:id/files`, message-scoped file endpoint, or similar access-layer path may be denied even when the same alias works through `/files`, `/r/:token`, or the decorator directly. Conversely, a raw alias that resolves to a different tenant-scoped row at the access layer cannot bypass the decorator because the decorator re-resolves and enforces authority before storage IO. No cross-tenant read bypass was confirmed.

**Bounded minimal fix:** If raw aliases are intended to work uniformly on KB/message-scoped routes, extend the shared access-layer file resolution to consult `RegisteredResourceAliasCatalog` (with current authority, unique-match, and exact-backend checks) before applying binding checks, using the canonical resource identity for binding lookup. Otherwise document that raw aliases are supported only on the routes that resolve at the file decorator and return a deterministic forbidden response on the access-layer routes.

---

## Runtime and approval statement

- Runtime execution: **NOT_RUN**.
- No build, test, lint, install, credential, browser, DB, or queue operation was executed by this reviewer.
- Model identity: **UNKNOWN** (not externally verifiable).
- No full P0 approval is granted. Findings above distinguish confirmed production behavior from source concerns and compatibility changes; final acceptance requires runtime validation by the coordinating owner and resolution of the listed concerns as desired.
