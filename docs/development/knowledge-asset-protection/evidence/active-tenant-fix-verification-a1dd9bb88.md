# Bounded fix verification: active workspace grant checks (a1dd9bb88)

- Task: `task_fb7500d8a838` / dispatch `ctx_f72e86fd2a6f`
- Pinned commit reviewed: `a1dd9bb88aaa57fe3d4fb0cffc4e82ac0c355f88`
- Prior reviewed baseline: `e646238085ae17dcb2b775d911a507ec6046eb59`; intervening parent `3179172d5` is the previously observed test-only MCP fixture adaptation.
- Reviewer session label: Claude Code / Orca Worker (`orca_session_id:0ba507e0-9f0a-4040-9349-8ca698ed9a2f`)
- Actual routed model: **UNKNOWN** (not proven by metadata)
- Method: static, read-only review of the pinned diff only, via `git show`/`git diff`/`git grep`. No runtime operations, helpers, edits, or nested agents. Only this report was written outside the repository.
- Tests: **NOT_RUN personally**. Coordinator-reported Linux `3179172d5` baseline (407 PASS / 0 FAIL / 0 SKIP plus native app build PASS, receipt available) was not executed or independently verified here. The new `a1dd` test run is pending and was not seen.

## Verdict on finding 1

**Closed at source for the reviewed path.** The previous message/temporary-document web-grant bypass for a disabled or soft-deleted workspace is now denied at issuance, redemption, and the `/r` route, with no new ordinary private/shared/session regression found in the changed code.

### Evidence at `a1dd9bb88`

1. Shared helper `requireActiveGrantTenants` requires both issuer and owner tenant rows to have `status='active'` and `deleted_at IS NULL`, deduplicating when the issuer and resource tenant are equal:
   `internal/application/service/asset_grant_owner_policy.go:14-33`. Missing/zero IDs fail closed (`:17-19`), and the SQL count must equal 1 or 2 (`:20-31`).
2. Issuance calls it before principal-specific authority, including system-task and machine issuance:
   `internal/application/service/asset_grant_authority.go:45-48`.
3. Redemption calls it immediately after loading the active resource, before binding and issuer checks:
   `internal/application/service/asset_grant_revalidation.go:61-67`. `ResolveAccessGrantContext` invokes `RevalidateIssuedGrantContext`/`RevalidateIssuedGrant` (`internal/application/service/resource.go:546-580`), so direct catalog resolution also denies.
4. `/r` adds a defense-in-depth resource-tenant status gate returning 404:
   `internal/router/files.go:294-298` (`tenant == nil || tenant.Status != "active"`). Soft-deleted tenants are already excluded by `GetTenantByID`, and disabled/inactive tenants now fail explicitly.
5. New tests cover the exact prior gaps:
   - `TestResourceGrantWebTemporaryOwnerUsesCurrentSessionPolicy` adds `tenant_disabled` and `tenant_deleted`, asserting both redemption and re-mint fail (`internal/application/service/asset_grant_web_owner_test.go:13-62`, cases `:49-52`, assertions `:54-61`).
   - `TestResourceGrantRouteMessageStopsWhenWorkspaceIsUnavailable` creates a session-owned message artifact, confirms 200 before mutation, then asserts 404, no body disclosure, and failed re-mint for disabled and soft-deleted workspace (`internal/router/router_resource_grants_test.go:271-299`). This exercises a positive session-owned message owner rather than only the legacy empty-user fixture.

### Regression assessment

- Same-tenant private and session-owned flows require the one active tenant row (`wanted=1`); active fixture tenants satisfy this.
- Cross-tenant shared-KB flows require both the caller's active tenant and the resource owner's active tenant (`wanted=2`), consistent with the stated policy that either unavailable workspace revokes capabilities; no changed code assumes a single tenant for shared resources.
- Machine issuance already had an active-issuer-tenant requirement and remains compatible; the new check additionally covers the owner tenant.
- `/r` tenant check occurs after grant resolution and before storage resolution, preserving prior private response behavior (404 without body).

## Scope and remaining open items

- **Finding 2 remains explicitly open**: historical/copied resources with empty persisted content hashes are not changed by `a1dd9bb88` (no changes to `internal/application/service/file/resource_catalog.go` or `internal/application/service/resource.go`). No historical rows or deleted data were changed, and `CopyFile` compatibility is not claimed fixed.
- R4 machine policy and legacy HMAC/unregistered raw path gaps remain open as previously stated.
- **No full P0 approval** is given by this bounded verification.
