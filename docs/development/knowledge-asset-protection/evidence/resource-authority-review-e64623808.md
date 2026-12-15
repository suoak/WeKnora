# Independent read-only review: root web/machine resource authority since 1d4c2da88

- Task: `task_6bb8a4d5c622` / dispatch `ctx_1ea0670b51e5`
- Pinned production commit: `e646238085ae17dcb2b775d911a507ec6046eb59`
- Prior baseline for diff: `1d4c2da88`
- Reviewer session label: Claude Code / Orca Worker (`orca_session_id:0ba507e0-9f0a-4040-9349-8ca698ed9a2f`)
- Actual routed model: **UNKNOWN** (not established by task metadata)
- Method: static, read-only inspection via `git show`, `git diff`, and `git grep` at fixed commits. No source edits, helpers, tests, builds, network, SSH, credentials, configuration changes, or nested agents.
- Tests: **NOT_RUN personally**. The coordinator-reported Linux result at `e64623808` (406 pass / 1 fail, last failure an old MCP fixture expecting provider-native URLs without an application base) was not executed or independently verified here. The observed later commit `3179172d5` changes only `internal/mcpserver/resource_urls_test.go` (test-only adaptation); production review remains pinned at `e64623808`.
- Explicitly open and not re-reviewed here: R4 machine policy, legacy HMAC/unregistered raw path gaps. Earlier SQL findings F1-F4 were closed by a separate bounded Antigravity review and are not duplicated.

## Verdict

The reviewed changes correctly derive the operation per owner binding, enforce that operation through persisted token authority and redemption, rebuild a live web issuer identity from current membership, carry verified context through `/r` into storage, block provider-native URL fallback for registered resources, and hash multipart uploads before storage registration. I found **no full P0 approval** basis. I found one concrete policy bypass for a disabled workspace on message/temporary-document web grants, plus one upgrade/compatibility gap for resources that already have an empty content hash.

## Finding 1 (High if a workspace can be in `status != 'active'`): message/temporary web `/r` grants remain redeemable while the workspace is disabled

The web redemption path validates the user, membership, credential, binding, content hash, owner row, and session, but never validates that the resource tenant itself is active. A workspace transitioned to `disabled`/`inactive` while memberships remain active can still redeem a `/r` grant for a message- or temporary-document-owned resource until the grant expires.

Evidence chain at `e64623808`:

1. `RevalidateIssuedGrant` dispatches `PrincipalWebUser` to `revalidateWebIssuer` (`internal/application/service/asset_grant_revalidation.go:89-91`).
2. `revalidateWebIssuer` checks live user `is_active` (`:133-143`), live `tenant_members` row/role (`:144-155`), rebuilds web identity (`:159`), validates the issued credential (`:164-167`), checks the binding (`:172-174`), and for non-knowledge owners checks `resource.ContentHash` plus `webGrantOwnerAllowed` and `denyIfReferenceDetached` (`:175-183`). It never checks `tenants.status='active'` or `tenants.deleted_at`.
3. `webGrantOwnerAllowed` checks membership, issuer tenant equality with the resource tenant, live message/temporary-document row, exact temporary-document reference, and then `loadSessionForRead` (`internal/application/service/asset_grant_owner_policy.go:88-129`). It has no workspace-status check. `loadSessionForRead` (`internal/application/service/session.go:62-101`) uses `SessionRepository.Get` (`internal/application/repository/session.go:20-26,45-58`), which scopes tenant/id/user and GORM soft deletion only, not tenant status.
4. `/r` resolves the grant and context (`internal/router/files.go:285-293`), then loads the tenant via `GetTenantByID` (`:294-298`). `GetTenantByID` selects by `id` only (`internal/application/repository/tenant.go:35-44`) and does not require `status='active'`; GORM excludes only soft-deleted tenant rows (`internal/types/tenant.go:129-131`), so a soft-deleted tenant is excluded here and is not part of this bypass, but a status-disabled tenant is returned.
5. Storage checks do not close this for non-knowledge owners. `CheckAssetResourceRead`/`checkAssetFileRead` only considers bindings whose `owner_type` is `knowledge` or `knowledge_asset` (`internal/application/repository/asset_resources.go:92-135`); with a message/temporary owner there are no matching rows and it returns `(false, nil)`. `checkLegacySourceFileRead` likewise returns `(false, nil)` when no legacy/private path matches (`internal/application/repository/feishu_legacy_read.go:50-270`). `resourceCatalogFileService.GetFile` only rechecks that same asset read guard (`internal/application/service/file/resource_catalog.go:146-161`). The `/r` route then serves the file (`internal/router/files.go:302-334`).

Why existing tests miss it:

- `TestResourceGrantRouteHidesLostAccess` has a `workspace deactivated` case (`internal/router/router_resource_grants_test.go:184-186`), but its fixture uses a knowledge-owned resource. Knowledge grants are denied indirectly because `loadFacts` joins active tenants (`internal/application/service/asset_resource_access.go:155-158`).
- `TestResourceGrantWebTemporaryOwnerUsesCurrentSessionPolicy` mutates deleted, member_revoked, content_changed, detached, expired (`internal/application/service/asset_grant_web_owner_test.go:13-58`); it never mutates tenant status. Machine grants do check active tenant (`internal/application/service/asset_grant_revalidation.go:372-377`), and authenticated middleware rejects non-active workspace status (`internal/middleware/auth.go:530-536`), so the web message/temporary path is inconsistent with both.

Reachability caveat: I found no production HTTP endpoint in this tree that sets `tenants.status` to `disabled`/`inactive`; tenant creation sets `active` (`internal/application/service/tenant.go:63`), the public `PUT /tenants/:id` whitelist excludes status (`internal/handler/tenant.go:604-643`), and `DeleteTenant` is blocked when asset governance is enabled (`internal/application/service/tenant.go:185-188`; production wiring at `internal/container/container.go:540-551`) and soft-deletes memberships and the tenant in one transaction (`internal/application/repository/tenant.go:128-139`). Thus this is a concrete policy-bypass gap when a workspace is disabled through an administrative/ops/DB path or an external deployment path, not a demonstrated ordinary user-API transition in this tree. It should still be fixed because the product already treats disabled-workspace state as revoking access for knowledge and machine grants and middleware.

Suggested fix and tests: require the resource/issuer tenant to exist with `status='active'` and `deleted_at IS NULL` in `revalidateWebIssuer` (and for defense in depth in `issueWebAuthority` for message/temporary owners, or in shared owner policy plus `/r` tenant check). Add `/r` route and service tests for a message owner and temporary-document owner with `UPDATE tenants SET status='disabled'` and with tenant soft deletion, asserting 404/forbidden and failed re-mint.

## Finding 2 (Medium compatibility / fail-closed upgrade gap): resources with an empty persisted content hash cannot mint or redeem message/temporary web grants

`e64623808` fixes new multipart uploads to hash before registration (`internal/application/service/file/resource_catalog.go:96-113`), and `SaveBytes` hashes bytes (`:126-139`). But message- and temporary-document-owned web grants require a nonempty, stable `resource.ContentHash` both at issuance (`internal/application/service/asset_grant_authority.go:243`) and redemption (`internal/application/service/asset_grant_revalidation.go:179`). Several paths leave or can leave that field empty:

- Before `e64623808` (`1d4c2da88:internal/application/service/file/resource_catalog.go:87-107`), `SaveFile` registered resources with `ContentHash: ""`. Existing deployments can therefore contain message/temporary resources whose `resources.content_hash` is empty. I found no migration/backfill of `resources.content_hash`; migration `003072_resource_grant_authority` only adds the grant column (`migrations/versioned/003072_resource_grant_authority.up.sql:15`, sqlite equivalent), and the resource table default is empty (`migrations/versioned/000069_resource_registry.up.sql:13`).
- `CopyFile` still registers with an empty hash (`internal/application/service/file/resource_catalog.go:252`), and `Register` returns an existing tenant/location row without updating its `ContentHash` (`internal/application/service/resource.go:116-121`). I found no non-test production caller of `CopyFile`, so this is a latent forward-compatibility issue, not a demonstrated privilege bypass. Knowledge-owner grants use the document digest from `loadFacts` and are not blocked by this empty resource hash.

Effect is fail-closed (denied or GetFileURL error rather than unauthorized disclosure), but `/r` URL emission and grant issuance for pre-upgrade message/temporary resources with empty hashes will fail until those rows are repaired or re-uploaded. Suggested fix: hash in `CopyFile`, fill an empty hash when `Register` sees an existing row and receives metadata, and provide a controlled backfill/reconciliation for existing resources, with tests for legacy empty-hash message/temp resources.

## Additional checked notes (not reported as confirmed defects)

- Saved web pages bind message owner relation `web_page` and use a `web://` reference (`internal/application/service/agent_web_pages.go:63-67,89-96`). `denyIfReferenceDetached` only short-circuits relation `artifact` and otherwise searches message fields for the `resource://` handle (`internal/application/service/asset_grant_revalidation.go:485-512`). Current web-page Read calls storage directly rather than through `/r` grants, so I did not establish an ordinary-flow failure; flag for coverage if web-page resources later enter `/r` issuance.
- `applySessionUserScope` intentionally allows legacy empty/NULL `user_id` sessions for any tenant caller (`internal/application/repository/session.go:20-26`), matching documented tenant-level legacy/API session semantics. It is used by the detached-message route fixture (`internal/router/router_resource_grants_test.go:249-269`) but is not a new grant-specific privilege bypass relative to normal chat reads.

## Confirmed design properties

- Per-binding operation derivation and strict operation equality are enforced on issuance and redemption (`asset_grant_authority.go:203,360-368`; `asset_grant_revalidation.go:40-44,68-85`); machine issuance rejects download.
- Verified web identity is carried via `RevalidateIssuedGrantContext` and `freshGrantPolicyContext` into `/r` request context and storage resolution (`asset_grant_owner_policy.go:14-43,45-84`; `resource.go:546-580`; `router/files.go:282-319`).
- Registered resource URLs go through `/r/<token>` with no provider-native fallback (`file/resource_catalog.go:180-195`), and MCP rewriting rejects non-HTTP results (`storageurl/storageurl.go:127-150`).
- No edits were made; only this report was written outside the repository.
