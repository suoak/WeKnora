# Read-only security review: Resource Catalog temporary/historical read capabilities

- Repository: `E:/AIData/orca/WeKnora/recycle-tabs-polish`
- Reviewed commit: `301a0aa1bb35beba56d8d99ddf5d7d9752b88a11` (`git diff --stat 6bce8e6b0 301a0aa1b -- internal/` is empty; backend bytes equal to the UI baseline)
- Worktree state: clean (`git status --porcelain` empty). The parent's uncommitted `internal/types/feishu_legacy_read.go` SQL optimization was neither read as deployed nor modified.
- Model/provider: `deepseek-v4.1-flash` per the session environment label only; no independent provider verification was possible, so treat the model claim as UNKNOWN-verified.
- Nature of evidence: static source review plus existing unit tests. No live server, DB, queue, container, network or credential use. All live scenarios below are NOT_RUN.
- Scope: `ResourceAccessGrant` issuance/redemption; issuer/member/Personal-Key/document/source authority; shared-resource lifecycle; minimal integration with the existing `ResourceAuthorizer`/`AssetResourceAccessLoader`.

## Bottom line

A `ResourceAccessGrant` is a pure capability row: a token hash, a resource id, `read`, an expiry and an optional revocation timestamp. It records **who issued it for what, under which credential, for which document/KB/tenant, at which content version** nowhere (`internal/types/resource.go:115-123`; `migrations/versioned/000069_resource_registry.up.sql:42-50`). Redemption (`internal/application/service/resource.go:424-443`) revalidates only that the row is live, the resource is active, and the existing lifecycle/source guard does not object. That guard (`internal/application/repository/asset_resources.go:92-135`) only examines resources bound to `knowledge`/`knowledge_asset`, and returns "allowed" unconditionally when the asset-lifecycle guard plugin is not installed. Consequently a leaked or retained `/r/<token>` URL keeps reading the bytes for the rest of its TTL after the issuing actor loses membership, after a Personal Key is revoked, after a share is withdrawn, after a member is removed, and (for message/temporary-document-only resources) after any source change. The only code that ever writes `revoked_at` is knowledge trash/archive retention.

This is a real P0 availability-of-revocation gap, but it is a *design* gap, not a hidden exploit: issuance already requires a prior visible read, and tokens are 128-bit random (or HMAC-derived). The report below distinguishes verified code paths from unexecuted abuse.

## Verified findings

### F1 (P0, confidence high) — Grants bind nothing; redemption never rechecks effective authorization

Call chain, issuance:
`interfaces.FileService.GetFileURL` -> `resourceCatalogFileService.GetFileURL` (`internal/application/service/file/resource_catalog.go:164-180`) -> `resourceCatalog.CreateAccessGrant` (`internal/application/service/resource.go:286-332`) -> `checkAssetResourceRead` (lifecycle/source guard only) -> `reuseOrCreateDerivedGrant` (`:343-388`, HMAC token `resource_grant:v1:<resourceID>:<windowStart>`) -> `CreateGrant`.

Call chain, redemption:
anonymous `GET/HEAD /r/:token` (`internal/router/files.go:268-330`) -> `ResolveAccessGrant` (`internal/application/service/resource.go:424-443`) -> `GetValidGrant` `WHERE token_hash=? AND revoked_at IS NULL AND expires_at > ?` (`internal/application/repository/resource.go:134-146`) -> `GetByID` active resource -> `checkAssetResourceRead` -> `legacyFilePreflight` (`internal/router/feishu_legacy_files.go:15-27`) -> `TenantService.CheckLegacyFileRead` (`internal/application/service/tenant.go:36-40`) -> `checkAssetFileRead` + `checkLegacySourceFileRead` (`internal/application/repository/asset_resources.go:137-145`).

Missing at redemption: any reconstruction of the issuing principal, caller, tenant membership, Personal-Key/API-key liveness, KB share, agent share, portal document, session ownership, or document/version equality. `access_scope` is written as `read` and never consulted. There is no operation or document binding to compare against.

Route anonymity is proven by registration order: `serveResourceGrants(...)` is called at `internal/router/router.go:213-215`, while `r.Use(middleware.Auth(...))` is at `:228`. The handler therefore has no `types.Principal`, `types.Caller`, or API-key scope to revalidate even if it wanted to.

Observed consequence per scenario:
- (a) issuing user loses tenant membership/role: grant still streams until `expires_at`.
- (b) Personal Key revoked: redemption does not read `tenant_api_keys`; the key is only checked at issuance time by the caller that minted the URL (`internal/application/service/asset_resource_access.go:299-360` is the live check, and it is **not** on the grant path).
- (c) member removed / session ownership changed: no revocation writer, no check.
- (d) source explicitly revoked: detected only when the resource has a live `knowledge`/`knowledge_asset` binding and the legacy+asset guards are enabled (`internal/types/feishu_legacy_read.go:144-161`, `internal/types/asset_source_visibility.go:39-56`). Message- and temporary-document-only resources return `(false, nil)` = allowed (`asset_resources.go:118` filters `owner_type IN ('knowledge','knowledge_asset')`).
- (e) document trashed: `protectBindings` revokes every grant on the resource (`internal/assetlifecycle/recycle/store.go:409-427`). This is the sole `revoked_at` writer in the non-test tree.

Also note the deterministic token: `derivedGrantToken` (`resource.go:397-408`) makes the token a function of `resourceID + time window` only. Anyone who can compute the HMAC (holder of `SYSTEM_AES_KEY`) or observe the DB hash cannot trivially invert it, but the token is *issuer-independent*: one leaked URL is equivalent to any other for that resource/window, and there is no way to revoke one issuer's copy without revoking all.

### F2 (P0, confidence high) — No revocation plumbing on access-loss events

Search of the committed tree shows `resource_access_grants.revoked_at` written only in `protectBindings`. Revoking a Personal Key (`internal/application/repository/tenant_api_key.go:286` and siblings), removing a KB/agent share, deleting a tenant member, deactivating a user, or expiring a session leaves existing grants valid. Residual exposure is bounded only by TTL: 2h for `/r/` grants (default and call-site value) and up to 24h for provider-native presigned URLs (F7). This is exactly the "issuer loses access" case the review asked about.

### F3 (P1, confidence high) — Shared physical resources: over-revocation and no restore-time regeneration

`protectBindings` revokes by `resource_id` (`store.go:421-423`) with no reference to the trashed knowledge id or to other owners. If a physical object is bound to two documents (one trashed, one live), or to a live message/temporary-document owner, trashing one knowledge invalidates every capability URL for all of them. Because `reuseOrCreateDerivedGrant` refuses to re-insert over the revoked tombstone (unique token hash; `resource.go:366-384`), the next render falls back to a random token and recovers — so this is transient availability loss, not disclosure. `FinishRestore` (`internal/assetlifecycle/recycle/restore.go:57-120`) does not revive grants, which is correct; a fresh render after restore works because the resource stays active.

Direction of the defect is therefore "deny too much", which is safe, but it breaks authorized image rendering for unrelated documents and should be narrowed when adding issuer/document binding.

### F4 (P1, confidence high) — Guard scope depends on deployment state and binding type

`checkAssetFileRead` early-returns `(false, nil)` when `AssetLifecycleGuardsEnabled` is false (`internal/application/repository/asset_resources.go:93-95`; plugin installed only when `knowledge_trash_records` exists, `internal/container/container.go:1066-1072`). A deployment that has `resource_access_grants` but predates migration 003069 therefore serves tokens with **no** lifecycle or source check. Separately, even with guards on, resources bound only to `message`/`temporary_document` are never checked. `CreateAccessGrant` itself performs no principal/relation check at all: any code path that can name a `resource://` reference and call `GetFileURL` mints a 2-hour anonymous capability (`resource.go:286-332`). Today's callers are believed authorized upstream, but the boundary is assumed, not enforced.

### F5 (P0 for compatibility, confidence high) — Historical grants cannot be revalidated and must fail closed

Because the table has no issuer/version columns, no migration can reconstruct who minted a row. Any fix must treat `authority_version = 0` as untrusted at redemption and force a re-mint on next render. Without that, the new enforcement is bypassable by replaying a pre-deploy URL. Old `/r/` links embedded in already-delivered IM messages will 404 after enforcement until the message is re-rendered; this needs an explicit rollout note and a short shadow/observe window, not silent denial.

### F6 (P2) — Minor
- Invalid token yields 404, denied-by-guard yields 403 (`files.go:282` vs `feishu_legacy_files.go:23`). Low-value oracle; unify on 404.
- `access_scope` is unvalidated at redemption; a future `write`/`download` scope would be silently honored.
- `DeleteExpiredGrants` is opportunistic (`resource.go:299`), so revoked tombstones and expired rows can accumulate under low traffic; not security-relevant.

### F7 (cannot be fixed in application code) — Provider-native signed URLs already issued

When `APP_EXTERNAL_URL` is unset, or the reference is a legacy provider path, `GetFileURL` delegates to the inner provider service (`resource_catalog.go:179`): S3/COS/OSS/KS3/TOS sign 24h URLs with storage credentials (`file/s3.go:369-388`, `file/cos.go:276-292`, `file/oss.go:358-382`, `file/ks3.go:341`, `file/tos.go:337`). The `/api/v1/files/presigned` surface is likewise an HMAC over `filePath + tenantID + expiry` only (`internal/utils/presign.go:61-70,86-98`; handler `internal/router/files.go:565-649`) with no grant row and no issuer. Once such a URL is in a client's hands, WeKnora cannot retract it. The only remedies are storage-side: rotate the credential/access key, change bucket policy, or re-key the object. Any containment claim for these URLs is out of scope for this code change.

## Legitimate issuers/consumers that must keep working

| Surface | Entry point | Current identity | Binding requirement |
|---|---|---|---|
| Web API `url_mode=public` | `storageurl` `NewRequestRewriter` (`request.go:29-45`), `Rewriter.resolve` (`storageurl.go:104-148`) | web user principal + caller | issuer user, tenant, KB/document; live membership |
| KB image/chunk rendering | `internal/router/routes_knowledge.go:145-175` (`Viewer`, `KBAccessRead`) | web user | same |
| Personal MCP | `internal/mcpserver/resource_urls.go:113-129` per-KB `ResolveKBFile` | web user + user-MCP key | credential `KeyID` must be persisted and rechecked live |
| Machine / service API keys | `/files` via `AllowFileServeAPIKey` (`internal/middleware/api_key_gate.go:186-203`), tenant API key principal | api_tenant | tenant key id + capability, live revocation |
| IM channels | `internal/im/service.go:424-445`, `PrincipalIMUser` + `system-<tenant>` user, viewer | IM principal | channel id/tenant; revalidate channel enabled + tenant active, **not** user membership |
| Internal parser/DocReader | `temporary_document.go:267-280` uses `GetFile` (not URL); FAQ export uses `GetFileURL` (`knowledge_faq_import.go:312`) | task/system | explicit `system` issuer variant with its own proof; no synthetic all-powerful principal |
| Embed | `WithForcedHandleMode` (`storageurl/mode.go:49-57`; `handler/embed_channel.go:676`) | embed principal | handle mode never mints public grants today; preserve |

The unified `ResourceAuthorizer` already encodes the correct live checks, but it is wired only to asset lifecycle flows (`asset_lifecycle.go:157,186,462-485`; `asset_source_lifecycle.go:213`). Its `AuthorizeBatch` hard-requires `PrincipalWebUser` with `principal.ID == caller.UserID` (`access/resource_authorization.go:120-125`) and its loader repeats that gate (`asset_resource_access.go:78-81`). That is why it cannot be reused verbatim on an anonymous redemption path.

## Minimal production adaptation (no new permissions framework)

### 1. Persist server-owned grant authority (new migration)

Add `migrations/versioned/003072_resource_grant_authority.{up,down}.sql`; do not edit applied `000069`/`000072`.

```
ALTER TABLE resource_access_grants
  ADD COLUMN IF NOT EXISTS authority_version     SMALLINT     NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS issuer_principal_type VARCHAR(32)  NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS issuer_principal_id   VARCHAR(512) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS issuer_user_id        VARCHAR(512) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS credential_key_id     BIGINT       NULL,
  ADD COLUMN IF NOT EXISTS tenant_id             BIGINT       NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS knowledge_base_id     VARCHAR(36)  NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS knowledge_id          VARCHAR(36)  NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS document_version      BIGINT       NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS content_hash          VARCHAR(64)  NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS operation             VARCHAR(24)  NOT NULL DEFAULT 'read';
CREATE INDEX IF NOT EXISTS idx_resource_access_grants_issuer
  ON resource_access_grants (issuer_user_id, tenant_id) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_resource_access_grants_key
  ON resource_access_grants (credential_key_id) WHERE revoked_at IS NULL;
```

`authority_version = 1` for rows minted by the new code; `0` means legacy and must be denied at redemption (F5). This is server-owned: never accept these fields from HTTP, and never synthesize them from user Metadata.

### 2. Capture authority at issuance

In `CreateAccessGrant` (`resource.go:286-332`) require a persisted issuer:
- From ctx: `types.PrincipalFromContext` + `types.CallerFromContext` + `TenantAPIKeyScopeFromContext`.
- Resolve the target document from `resource_bindings` (the `knowledge` binding, if any) to record `tenant_id`, `knowledge_base_id`, `knowledge_id`; for message/temp-document owners record owner type/id in a separate `owner_type/owner_id` pair (add these two narrow columns if the team wants one schema step) and skip document-version checks.
- Record `document_version`/`content_hash` from the live `knowledges` row + `resources.content_hash`.
- Reject issuance with no attributable principal. Add a narrow `CreateSystemGrant(ctx, reference, ttl, proof)` used only by internal task paths, with `issuer_principal_type='system'` and a proof value that redemption can revalidate; do not reuse a user identity.
- Change the derived-token input to include the issuer (`resource_grant:v2:<resourceID>:<issuerPrincipalID>:<window>`) and key grant reuse by `(resource_id, issuer_principal_id, window)`. Otherwise per-issuer revocation is impossible and two users collide on one token.

### 3. Revalidate at redemption through the real authorizer

Factor the per-fact composition (`resourceOperationAllowed`, `BaseAllowed/SourceAllowed/DocumentAllowed`, `ValidUntil`) out of the loader's ctx-gated entry so it can be called with a **persisted** issuer, e.g. `AssetResourceAccessLoader.LoadIssuedGrantFacts(ctx, grant, op)`. Reuse exactly the existing live checks: user active + tenant member active, `liveAssetCredential` by `credential_key_id`, KB/agent shares, portal docs, `CheckKnowledgeSourceAuthority`, optional `DocumentReader`. IM/system rows take their own branch (channel enabled, tenant active). Then `ResolveAccessGrant` denies unless every fact allows and, when `knowledge_id` is set, requires that same live document still exists, is not trashed/archived/revoked, is still bound to this resource with a read relation, and its current `updated_at`/`file_hash` still matches the recorded version. A mismatch means deny + re-mint on the next authorized render (this is the "old formal-knowledge grant failure/regeneration" behavior). Redemption must construct a fresh loader context (the loader already strips portal snapshot and legacy read caches at `asset_resource_access.go:88-90`); never reuse a deletion-time `PermissionSnapshot` — those are audit-only (`recycle/store.go:40-43`, `restore.go`).

Keep `ResourcePurge` default-deny and keep document-body reads (`DocumentReader`) separate from file reads; a `/r/` grant must never become a `DocumentFile` or text-read authority.

### 4. Revoke on access loss, narrowly

- Add `RevokeGrantsForUser(tenant, userID)` and `RevokeGrantsForCredential(keyID)` repository methods; call them from member removal/deactivation, role downgrade, and Personal-Key revocation. Cheap, bounded `UPDATE ... WHERE revoked_at IS NULL`.
- Narrow `protectBindings` (`store.go:409-427`): revoke only grants whose recorded `knowledge_id` is the trashed document, or whose document binding is this knowledge (legacy rows already denied). Fall back to resource-wide revocation only when no other live binding remains. This fixes F3 without opening shared objects.
- Prefer live revalidation (step 3) as the primary control; event-driven revocation is defense-in-depth for surfaces that cannot revalidate per request (IM long streams).

### 5. DI / wiring, no cycle

`AssetResourceAccessLoader` deps are `db`, `TenantAPIKeyRepository`, `KBShareService`, `AgentShareService`, `DocumentReadPolicy`, `PortalMCPKnowledge` (`asset_resource_access.go:21-39`). `KBShareService`/`AgentShareService` depend on repos + audit (`service/kbshare.go:47-59`, `service/agent_share.go:119-127`), never on `FileService` or `ResourceCatalog`, so injecting the loader (or a thin `GrantAuthority` facade) into the catalog path adds no cycle. Do **not** thread it through `file.NewResourceCatalogFileService` at `container.go:1255`, which is constructed before the loader moves; instead add an optional `SetGrantAuthority(...)` on `resourceCatalog` (or a decorator) wired at `container.go:272-273` and guard nil for tests. Keep the current `checkAssetResourceRead` call in `CreateAccessGrant` as the first gate.

### 6. Migration / compatibility / rollback

- Up: additive, defaulted, no backfill; legacy rows become `authority_version=0` and are denied at redemption. Ship with a shadow mode (`GRANT_AUTHORITY_ENFORCE=false` logs would-deny) for one release, then enforce.
- Token format change (v1 -> v2) means pre-deploy derived tokens stop resolving; random pre-deploy tokens also fail the version gate. Expected 404s for embedded IM images until re-render; document this in release notes.
- Down: revert code first (it must tolerate missing columns), then drop columns/indexes in the down migration. `revoked_at` values survive; rollback must not resurrect revoked access.
- Do not open the recycle/purge path, and do not let restore re-activate old grants (`restore.go` already leaves them revoked).

## Test plan (all NOT_RUN; coordinator to implement)

Existing coverage confirmed: `internal/application/service/resource_test.go:129,153,172,199` (reuse, per-resource, revoked tombstone, no-key); `internal/router/router_files_test.go:221` (grant serves URL) and `:593` (revoked shared agent denies on the authenticated message route); `internal/mcpserver/resource_urls_test.go:175,223` (denied references mint zero grants); `internal/assetlifecycle/recycle/store_test.go:295,399,573,607` (retention, serialization, restore reauth, audit-only snapshot).

Add:
1. `resource_test.go`: legacy `authority_version=0` denied; per-issuer token isolation; redemption denied after user deactivation, member removal, credential revocation; content-hash/`updated_at` drift denies; grant scoped to a document that moved KB denies.
2. `router_files_test.go`: `/r/` 404 after each access-loss event; knowledge-bound source revocation denies; message-only resource with no live session/owner denies; **shared-resource preservation**: trash doc A, doc B's grant still 200; restore does not revive the revoked token but a fresh render 200.
3. New IM test: channel disabled -> deny; enabled -> 200; synthetic `system-<tenant>` user never satisfies a web-membership check.
4. `mcpserver/resource_urls_test.go`: denied references still mint zero rows, and successful ones persist the Personal-Key `credential_key_id`.
5. `recycle/store_test.go`: narrow `protectBindings` leaves other owners' grants live; resource-wide fallback only when no live binding remains.
6. Presigned/provider surfaces: assert in code review (not testable) that no app path claims revocability for provider-native URLs.

## What cannot be fixed by application code

Provider-native signed URLs already delivered (S3/COS/OSS/KS3/TOS, 24h) and pre-existing `/api/v1/files/presigned` links remain valid until expiry; only storage-credential rotation or bucket-policy change retracts them. Pre-deploy `/r/` links can be hard-denied by the `authority_version` gate, but any link already fetched cannot be un-fetched.

## Status

Static review complete. No P0 approval or completion is claimed; the Coordinator owns implementation and reproduction. No edits, commits, installs, stack operations, credential reads, or network access were performed.
