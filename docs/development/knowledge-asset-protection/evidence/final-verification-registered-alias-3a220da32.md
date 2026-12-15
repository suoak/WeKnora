# Independent Read-Only Final Verification Report

- Task: `task_177b1bbf70a4` / dispatch `ctx_d6cba6f1508e`
- Prior report: `review-7d1384808.md`
- Verification range: `7d1384808fd66ba1fdc88a4e3f961094d820cdc2..3a220da32fcee6bb180e99a69ac9d0179300fc1f`
- Target commit: `3a220da32fcee6bb180e99a69ac9d0179300fc1f`
- Integrated head inspected: `181992d1fb45ad5e8a750fa1e2af501614db7908` (R4/R5 integration)
- Method: committed-source inspection via `git show`, `git diff`, and `git grep` from the current worktree root only.
- Source edits / installs / builds / tests / credentials / provider configuration: **none performed**.
- Runtime status: **NOT_RUN** personally.
- Model: **UNKNOWN** (harness text identifies `deepseek-v4.1-flash`, but this is not externally verifiable).
- Overall result: **Requested fixes are present at target and unchanged in the integrated head. No new concrete regression was found. No full P0 approval.** Linux/runtime validation remains pending with the root owner.

## Verified scope

`git diff --stat 7d1384808 3a220da32` changes only three files (70 insertions, 60 deletions):

1. `internal/application/repository/resource_alias.go`
2. `internal/application/service/resource_alias.go`
3. `internal/application/service/resource_alias_test.go`

The same three files are byte-identical between `3a220da32` and integrated head `181992d1f` (`git diff --stat 3a220da32 181992d1f` over the alias files is empty).

## Verification checklist

### 1. Unused permissive persistent `SystemTask` branch and positive test removed — PASS (source inspection)

- `CheckRegisteredResourceRead` no longer exists at target or integrated head (`git grep` over all `internal/**/*.go` at both commits returns no match).
- `ResolveRegisteredResourceAlias` now unconditionally calls `s.authority.IssueGrantAuthority(ctx, r)` at `internal/application/service/resource_alias.go:69-75`; there is no `PrincipalSystemTask` special branch in alias resolution.
- The positive worker test `TestRegisteredPhysicalAliasAdmittedSourceWorkerRead` is gone. It was replaced by `TestRegisteredPhysicalAliasSystemTaskAuthority` at `internal/application/service/resource_alias_test.go:117-142`.
- That test now asserts a persistent alias is denied for a server-issued task context: `require.ErrorIs(t, err, access.ErrForbidden, "a task KB grant cannot authorize a persistent system-task alias")` at lines 125-126.

### 2. Persistent task raw aliases denied under ordinary grant policy — PASS (source inspection)

- `IssueGrantAuthority` routes `PrincipalSystemTask` directly to `issueSystemTaskAuthority` at `internal/application/service/asset_grant_authority.go:50-52`.
- `issueSystemTaskAuthority` requires the installed `TaskKBGrant`, matching resource and caller tenant, and exact principal ID (`:87-91`); requires `resource.Lifecycle == ResourceLifecycleTemporary`, active state, and nonempty `ContentHash` (`:92-95`); requires zero persisted bindings (`:96-104`); and requires a live KB (`:105-111`).
- A persistent resource, or any resource with an owner binding, can therefore not pass this authority path. The alias test exercises both denial of the persistent bound alias (`resource_alias_test.go:125-126`) and denial of persistent `CreateAccessGrant` (`:127-128`).
- Grant redemption re-applies the same temporary/unbound constraints in `revalidateSystemTaskIssuer` (`internal/application/service/asset_grant_revalidation.go:259-285`).
- The only production assignment of `SystemTaskPrincipal` remains the FAQ failed-entries report path (`internal/application/service/knowledge_faq_import.go:265-267`), which targets a newly created temporary CSV.

### 3. Temporary rendering still allowed — PASS (source inspection)

- `Register` marks a resource `temporary` when `meta.Temporary` is true and records the supplied content hash (`internal/application/service/resource.go:133-136,142-155`).
- `TestRegisteredPhysicalAliasSystemTaskAuthority` registers `local://1/exports/task.csv` with `Temporary: true, ContentHash: "task-hash"` and resolves the raw alias without error at `internal/application/service/resource_alias_test.go:129-133`.
- This succeeds through the ordinary grant authority because the object is temporary, active, hashed, unbound, and covered by the exact task KB grant (`asset_grant_authority.go:87-111`); redemption also continues to allow the same shape (`asset_grant_revalidation.go:267-284`).

### 4. Missing repository adapter fails closed; production wiring proven — PASS (source inspection)

- When the repository does not implement `interfaces.RegisteredResourceAliasRepository`, `ResolveRegisteredResourceAlias` now returns `access.ErrForbidden` instead of `(nil, nil)` at `internal/application/service/resource_alias.go:26-29`.
- Canonical `resource://` input still returns `(nil, nil)` before the adapter lookup (`:23-25`), preserving canonical behavior.
- A successful empty lookup still returns `(nil, nil)` (`:30-33`), preserving unrelated raw IO.
- `TestRegisteredPhysicalAliasProductionAdaptersAndMissingLookup` at `internal/application/service/resource_alias_test.go:148-173` verifies:
  - the production repository implements the alias repository and the catalog implements the alias catalog (`:151-154`);
  - a wrapper repository without the alias lookup returns `ErrForbidden` for a raw path (`:155-158`);
  - canonical `ResolvePath` still works through a catalog whose repository lacks the lookup (`:159-167`);
  - an actual unregistered raw path returns `nil, nil` through the real catalog (`:168-172`).
- Compile-time assertions now prove the concrete implementation wiring:
  - `var _ interfaces.RegisteredResourceAliasRepository = (*resourceRepository)(nil)` at `internal/application/repository/resource_alias.go:11`;
  - `var _ interfaces.RegisteredResourceAliasCatalog = (*resourceCatalog)(nil)` at `internal/application/service/resource_alias.go:12`.
- Concrete production construction:
  - `repository.NewResourceRepository` returns `&resourceRepository{db: db}` (`internal/application/repository/resource.go:17-19`) and is registered unconditionally in `BuildContainer` (`internal/container/container.go:332`).
  - `service.NewResourceCatalog(repo)` returns `&resourceCatalog{repo: repo}` (`internal/application/service/resource.go:85-87`), and the container constructs and wires it at `internal/container/container.go:348-361`.
  - The other production constructors also pass `repository.NewResourceRepository` (`internal/application/service/agent_web_pages.go:131`, `internal/application/service/asset_lifecycle.go:294`).
- Residual conditional source concern: the file decorator still type-asserts the *catalog* extension at `internal/application/service/file/resource_catalog.go:154-166,221-233`. A custom non-production catalog wrapper that omits `RegisteredResourceAliasCatalog` would skip alias enforcement before `ResolvePath`; production concrete constructors cannot omit it (compile assertions plus container construction), so no production bypass path was found. This is a defense-in-depth note, not a confirmed regression.

### 5. Viewer original/attachment denial vs derived-image allow — PASS (source inspection)

- `TestRegisteredPhysicalAliasViewerRequiresDownloadAuthority` at `internal/application/service/resource_alias_test.go:175-191`:
  - starts as a Viewer fixture whose resource is bound with `ResourceRelationExtractedImage`;
  - resolves the derived image alias successfully as a Viewer (`:182-184`);
  - adds a `source_file` or `attachment` binding for the same owner and requires `access.ErrForbidden` (`:175-177,185-187`).
- Policy basis:
  - `grantBindingOperation` returns `ResourceDownload` when any binding for the same owner has relation `source_file` or `attachment` (`internal/application/service/asset_grant_authority.go:365-376`).
  - `loadFacts` requires `OrgRoleEditor` for download and adds `Contributor` for own-tenant download, versus Viewer for read-only asset operations (`internal/application/service/asset_resource_access.go:228-241`).
- This verifies the stricter original/attachment policy now explicitly tested by the diff. The earlier compatibility concern is therefore an intentional, tested policy choice rather than an accidental regression; no full runtime approval is implied.

### 6. No new concrete regression / unchanged limits — PASS (source inspection)

- Alias resolution retains the previously verified guards: exact inner-path/backend matching, unique-match/ambiguity rejection, persisted identity validation, active/non-deleted/not-expired state, asset read guard, and authority required (`internal/application/service/resource_alias.go:34-72`).
- File decorator behavior is unchanged from the reviewed target: backend pinning in `resolveRead` (`internal/application/service/file/resource_catalog.go:153-166`), read authority rechecks around streaming (`:169-201`), canonical `/r/` URL issuance (`:203-219`), and copy checks (`:263-322`). Existing file alias tests remain present at `internal/application/service/file/resource_alias_test.go:33-84`.
- **Unchanged KB/message raw-alias limitation:** access-layer file resolution still uses canonical-only `ResolvePath` (`internal/application/access/files.go:28-54`, `ResolveKBFile` at `:58-96`, `AuthorizeMessageFile` at `:190-262`). Differently wrapped raw aliases remain unsupported there; the target code comment now explicitly documents this at `internal/application/service/resource_alias.go:17-18`. This is a documented compatibility limit, not a new bypass.
- **Unchanged unregistered legacy-native-provider URL limit:** unregistered raw paths still fall through to the native `inner.GetFileURL` at `internal/application/service/file/resource_catalog.go:218`; the existing test continues to expect that native URL for an unregistered raw path at `internal/application/service/file/resource_alias_test.go:79-82`. This remains outside this diff and open.
- The integrated head changes other policy files for R4/R5 (including `asset_grant_authority.go` and `router/files.go` formatting/checks), but the alias implementation and tests are identical to the verified target; no alias-specific regression is introduced by integration. Full integrated runtime behavior remains for the root owner to validate.

## Conclusion

All five requested conditions are confirmed by committed source inspection at `3a220da32` and remain true at integrated head `181992d1f`. The only remaining notes are conditional defense-in-depth for non-production catalog wrappers and the unchanged, documented KB/message raw-alias and unregistered legacy-native URL limitations. Runtime was **NOT_RUN** personally, Linux/runtime validation is still pending, model is **UNKNOWN**, and no full P0 approval is granted.
