# Bounded R4 tenant-API credential authority handback — task_c8845f32ea94 / ctx_457bafa283c1

## State at handback

- Worktree: `E:/AIData/orca/WeKnora/recycle-tabs-polish`
- Branch: `suoak/recycle-tabs-polish`
- HEAD: `621ec78a4bc3e453242bb90769b8b7fdfca14281` (`test(assets): verify uniform deployment and fresh four-format recovery`)
- Working tree: clean (`git status --short` produced no output).
- No files were created, edited, formatted, deleted, staged or committed by this worker.
- No new commits exist. All existing commits were preserved; no reset, rebase, force-push, stash, worktree or other-workspace operation was performed.
- Runtime tests/builds: **NOT_RUN** (Windows linking intentionally not attempted; no `go test`, `go build`, service/router link or lint run). Only read-only repository inspection and git status/log/rev-parse checks were executed.

## Status

The bounded R4 implementation was **not implemented**. The elapsed window ended while still mapping existing production policy adapters and resolving design details. Handback is intentionally clean and reviewable by Codex.

Final completed action before handback: `git status --short && git rev-parse HEAD && git branch --show-current && git log -1 --oneline`, confirming the clean tree above.

## Requested CI findings

Not fixed in this handback because no edits were committed:
- `asset_grant_owner_policy.go:60` gofumpt
- `asset_grant_revalidation.go:224` unused `now` parameter
- `asset_grant_revalidation.go:163` assigned `db` value never used (SA4006)

These remain for the follow-up implementer. No lint config/baseline was changed.

## Files read/owned scope (all unchanged)

Allowed production targets:
- `internal/application/service/asset_grant_authority.go`
- `internal/application/service/asset_grant_revalidation.go`
- `internal/application/service/asset_grant_owner_policy.go`
- optional helper `internal/application/service/asset_grant_machine_policy.go` (not created)

Allowed tests (unchanged):
- new focused `asset_grant_api_credential_test.go` (not created)
- prerequisite narrow fixture update in `asset_grant_authority_test.go` to retain `documentaccess.Fixture` (`docs`) and use Coordinator's changing `f.issue(ctx, t)` signature (not made)

Coordinator-owned `internal/application/service/file/resource_catalog.go`, ops and acceptance evidence were not touched.

## Existing code facts and policy adapters mapped

### Grant issue/redeem seam
- `AssetResourceAccessLoader.IssueGrantAuthority` builds a fresh policy context and dispatches Web to `issueWebAuthority` or machine principals to `issueMachineAuthority`. For `PrincipalAPITenant` / `PrincipalAPIExternalUser`, request carries a `types.TenantAPIKeyScope`; live proof is currently only `CredentialKeyID != 0` + `liveMachineIssuer`.
- `IssueGrantAuthority` → `revalidateMachineIssuer` currently:
  - requires operation `Read`
  - `liveMachineIssuer`: for API principals only checks `tenant_api_keys` row `id`, `tenant_id`, not revoked, not expired.
  - `authorizedKnowledgeBaseForMachine`: returns `true` unconditionally for `PrincipalAPITenant` and `PrincipalAPIExternalUser` (the R4 gap).
  - `machineIssuerReachesKnowledgeBase`: same tenant returns true; cross-tenant relies only on `l.shares.CheckTenantKBPermission` as Viewer.
  - `denyIfResourceNotReadable`: lifecycle/source/content-hash checks only; no API capability, KB allowlist, full access, owner/type, or DocumentReader check.
- `issueMachineAuthority` skips `ResourceDownload` bindings, builds grant with `IssuerUserID` from caller (empty if synthetic), `CredentialKeyID` from request scope, and for knowledge uses `knowledgeBaseOf`, `machineGrantContentEvidence`, `authorizedKnowledgeBaseForMachine`, `machineIssuerReachesKnowledgeBase`, `denyIfResourceNotReadable`.
- `RevalidateIssuedGrant`: validates row authority/expiry/op/version/resource/tenants/binding relation, builds `freshGrantPolicyContext`, sets execution tenant, dispatches machine to `revalidateMachineIssuer`.
- `RevalidateIssuedGrantContext`: Web rebuilds full identity; machine currently sets only `WithCaller(TenantID, UserID, Viewer)`, `WithPrincipal`, `WithExecutionTenant` — no live `TenantAPIKeyScope`. For API principals this must be rebuilt from live key so `SessionOwnerIDFromContext` and `AuthorizeTenantAPIKeyKnowledgeBases` see current server-owned scope.
- `liveMachineOwner` checks message/session existence, temp document status/expiry, knowledge row; no per-key API session owner match.

### Production tenant API credential policy to reuse
- `types.TenantAPIKeyScope`: `KeyID`, `ScopeType`, `FullAccess`, `KnowledgeBaseRestricted`, `KnowledgeBaseIDs`, `Capabilities`; methods `Normalize`, `HasCapability`, `AllowsKnowledgeBase`, `AllowsKnowledgeBases`, `IsKnowledgeBaseRestricted`, `IsPlatform`.
- Middleware `authenticateAPIKeyRequest`: hashes token, rejects revoked or `now.After(expires)`; platform branch; tenant key requires tenant ID and matching X-Tenant-ID; `attachAPIKeyAuthContext` resolves:
  - tenant lookup through `tenantService.GetTenantByID` (401 on failure)
  - platform identity branch if `key.IsPlatform()`
  - else `userService.GetUserByTenantID` compatibility user (or synthetic `system-<tenant>`)
  - `resolveAPIPrincipal`: fallback `APITenant` id decimal tenant; config modes `tenant`, `direct_header` (`X-External-User-ID`, `RequireDirectHeader` behavior, `validateExternalUserID`), `signed_token` (JWT HS256 aud `weknora`, exp required, TTL <=24h, tenant claim match, subject validation, trimmed decrypted HMAC secret non-empty)
  - role Owner iff `key.FullAccess && !key.IsPlatform()` else Viewer
  - scope built from live key fields; `applyAuthSession` attaches context + Caller.
- `types.APIPrincipalConfig`: raw JSONB load caveat: `Scan` only accepts `[]byte`; SQLite TEXT can silently yield nil. Existing model `Value` encrypts `HMACSecret`; lenient decrypt failure yields `("", false)`, treat as unconfigured. Do not log or persist secrets.
- Route policy:
  - API knowledge reads: `apiKeyRetrieve(apiKeyFullAccess())`; `GET /knowledge-bases/:id`, `hybrid-search`, knowledge get/preview/download use `kRead = apiKeyRetrieve(apiKeyFullAccess())` with `KBAccessRead` (download also Editor KB access but no extra API operation policy).
  - `/knowledge-search` = `apiKeyRetrieve(apiKeyFullAccess())`.
  - Sessions/chat/message-scoped files/artifacts/message routes = `apiKeyChat(apiKeyFullAccess())`.
  - `/files` outside `/api/v1`: `AllowFileServeAPIKey()` admits `FullAccess || (!KB-restricted && retrieve)`.
  - KB-scoped `/api/v1/knowledge-bases/:id/files` uses `apiKeyRetrieve(apiKeyFullAccess())`, `AllowFileServeAPIKey()`, Viewer, `KBAccessRead`.
  - `APIKeyRouteAuthorizer.authorize` rejects absent policy/platform-only/auth checks; full access or matching capability; no policy side effects.
  - `storageurl.ResolveMode` rejects `resource_urls=public` for KB-restricted API key scopes (`ErrPublicModeForbidden`).
- API key repository / DB schema checked: tenant keys have `tenant_id` and no `owner_user_id`; platform keys `tenant_id NULL, owner NULL, full_access=0`; user_mcp keys `tenant_id NULL, owner_user_id set, full_access=0`; SQLite uses FK `_foreign_keys=on`; migrations are Go-based (`internal/database`, `internal/application/repository`), not SQL glob.
- `liveCredentialFor` is **user_mcp-specific** (requires `ScopeType == user_mcp` and owner match) and cannot be reused unchanged for tenant API keys.

### KB/access/document adapters
- `access.ResolveKB(ctx, KBRequest{Caller,...}, kb, required, shares, agents)`:
  - same-tenant caller gets Admin
  - `AuthorizeTenantAPIKeyKnowledgeBases(ctx, kb.ID)` is called (so a live `TenantAPIKeyScope` must be on context)
  - private KB owner mismatch denied
  - cross-tenant checks organization shares via `KBShareLookup`, then shared-agent lookup for Viewer if configured
  - does not itself check KB temporary/deleted state; caller must load live KB row and tenant active.
- `types.PrivateKBReadUser(ctx)` requires WebUser principal + UserIDContextKey matching Caller.UserID and non-synthetic; machine API principals get `""`; private KBs should therefore be denied for API principals via existing owner/source guard.
- `types.CheckKnowledgeSourceAuthority(db, knowledgeID, kbID)` includes `CheckPrivateKBRead` and source revocation guards.
- `DocumentReadPolicy` / `DocumentReader.Authorize`:
  - only WebUser principal with matching Caller allowed; keyed scope must be `user_mcp`, non-full-access, retrieve capability.
  - When `DocumentReadPolicy.enabled` is true, API/machine principals cannot pass DocumentReader and must be denied (no synthetic Web user). A disabled policy is baseline; missing reader must fail closed.
  - Existing `asset_resource_access.go` `loadFacts` applies DocumentReader for enabled policy over knowledge docs; no separate machine ACL should be invented.
- `types.CheckKnowledgeSourceAuthority` + `denyIfResourceNotReadable` remain the source/lifecycle/content proof adapter.
- `webGrantOwnerAllowed` currently uses `loadSessionForRead`; for API machine path need analogous exact session-owner check using `types.SessionOwnerIDFromContext` and `types.IsAPISessionOwnerID`, not admin-console fallback. `loadSessionForRead` has an Admin fallback that an API full-access key (Owner role) could otherwise exploit. `runtimeMayBypassAdminConsoleRead` requires `session.UserID == SessionOwnerIDFromContext(ctx)` for API principals; `SessionOwnerIDFromContext` derives `api_tenant_key:<tenant>:<KeyID>` for `APITenant` with live scope + tenant context, and `PrincipalAPIExternalUser` storage ID for external user. Revalidation context must include live scope and execution tenant.
- `resourceCatalog.CreateAccessGrant`: `CheckAssetResourceRead` → `Resolve` → `IssueGrantAuthority` → `reuseOrCreateDerivedGrant`/mint; reuse compares full authority fields and calls `RevalidateIssuedGrant`. `RevalidateIssuedGrantContext` is used by `/r/:token`.
- `resourceCatalogFileService.GetFileURL` (Coordinator-owned, unchanged): checks asset read, resolves resource, calls `CreateAccessGrant`, returns `/r/<token>`; non-resource falls back to provider URL (R5 residual, out of scope).
- Existing grant tests/fixture:
  - `asset_grant_authority_test.go` fixture creates `documentaccess.New(t)` but does not store `Fixture`; planned narrow change was to add `docs *documentaccess.Fixture` and `docs: f` for DocumentReadPolicy enabled test.
  - Coordinator is changing `grantAuthorityFixture.issue` to `issue(ctx context.Context, t *testing.T)` (new test should call `f.issue(ctx, t)`); do not edit Coordinator test files.
  - Existing machine tests cover IM channel liveness; existing context tests cover Web private KB reconstruction; no API tenant/external tests existed.

## Unresolved design/implementation decisions for follow-up

1. Build a live anonymous tenant API key loader (never select/log `api_key` or `key_hash` fields) reconstructing `TenantAPIKeyScope` from current row: exact raw `scope_type == 'tenant'`, matching tenant, owner null/NULL for tenant scope, not revoked, not expired, strict JSON parsing of `knowledge_base_ids` and `capabilities` (malformed deny). Treat request `TenantAPIKeyScope` as untrusted except KeyID needed to locate persisted credential; verify live values at both issuance and redemption; reject forged `FullAccess`, capability, KB allowlist and scope type snapshots.
2. Live `APIPrincipalConfig` loader via raw SQL `CAST(api_principal_config AS TEXT)` from active, non-deleted tenant; JSON decode + lenient decrypt of secret; fail closed on malformed config; reproduce middleware `resolveAPIPrincipal` outcomes for persisted API principal type/ID:
   - tenant mode/default: only `APITenant` allowed
   - `direct_header`: `APIExternalUser` allowed with valid remainder and valid external ID; `APITenant` only if `!RequireDirectHeader`
   - `signed_token`: only `APIExternalUser` allowed and only when secret is configured/non-empty; no proof of token remains at `/r/` redemption, so verify persisted identity against encrypted secret availability and valid principal shape; likely deny `APITenant` when signed-token mode is active unless fallback semantics explicitly allow? Decide with production middleware semantics and document conservative rule.
   - Validate principal ID tenant prefix, external ID non-empty, <=128 bytes, no control chars (matching `validateExternalUserID`), and capability shape.
3. Rebuild server-owned context on redemption (`RevalidateIssuedGrantContext`) for API principals: `WithCaller` with live role (Owner only if live `FullAccess && !Platform`, else Viewer), `WithPrincipal`, `WithExecutionTenant`, `WithTenantAPIKeyScope(liveScope)`. Ensure `SessionOwnerIDFromContext` works for API session ownership. Preserve cancellation stripping semantics; do not reuse request scope.
4. Define API capability required for machine grant read operations using existing route semantics: knowledge/document and message/attachment read paths require `FullAccess || retrieve`; raw `/files` style requires `FullAccess || (!KB-restricted && retrieve)`; never let read imply download; preserve skip of `ResourceDownload` bindings and existing machine download policy; never broaden IM/embed/MCP.
5. For knowledge KB scope: require live non-deleted KB row, active owning tenant, knowledge row matches KB/resource tenant, API scope allows KB, live principal identity/agent/share via `access.ResolveKB` (not blanket same-tenant true), private KB denied for machine principals, DocumentReadPolicy enabled denies unless existing DocumentReader authorizes (machine principal will not); apply `denyIfResourceNotReadable` content/lifecycle/source checks. Decide whether non-knowledge API owners also require DocumentReadPolicy denial or only knowledge path; prefer fail-closed where policy scope says denied document.
6. API session/temporary owner policy: require exact API session ownership (`types.IsAPISessionOwnerID(session.UserID)` and `session.UserID == SessionOwnerIDFromContext(liveCtx)`), same resource tenant/session live, reference checks (`denyIfReferenceDetached`, temp resource_ref/image_refs) and no admin fallback; do not trust request session identity.
7. Determine exact behavior when `DocumentReader` policy enabled for non-knowledge owners and when `l.document` nil; add tests for disabled baseline then enabled denial, plus capability removal, scope reduction, revocation/expiry, type/owner/tenant mismatch, principal config mode change/malformed config, forged request scope, operation/download boundary, and positive APITenant/APIExternalUser baseline.
8. Fix requested lint findings naturally while touching allowed files (`gofumpt` on owned changed Go files; remove/use `now` in `revalidateMachineIssuer`; avoid unused `db` assignment in `revalidateWebIssuer` or use it). Do not change lint config/baseline or Coordinator fixtures.
9. Run only formatting/diff/static checks available; runtime Go tests must remain honest NOT_RUN under Windows link constraint; Coordinator runs Linux packages/PostgreSQL. Preserve all commits, no push/merge/deployment/DB/queue/config/credentials/installs.

## Remaining scope explicitly out of this task

- Other R4 families (IM/embed/MCP) remain open and must not be folded into this bounded API tenant credential fix unless separately scoped.
- Legacy empty hashes/H2 and old HMAC/raw URL R5 remain open; do not claim solved.
- Coordinator evidence (uniform deployment, Schema3072, native 415 PASS/0 FAIL/0 SKIP, REST 17 PASS, readonly 8443 SDK 5 PASS, four-format REST restore PASS, H1 fixed) belongs to Coordinator and was not re-run or claimed as this worker's tests. Full P0 acceptance remains open.

## Model metadata

Harness metadata reports this session's model as `deepseek-v4.1-flash`; actual routed model is not independently verifiable from safe metadata in this worker context, so routed model is **UNKNOWN**. No credentials were read.
