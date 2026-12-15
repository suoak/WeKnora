# Coordinator independent review, round 1 — 0c219d784

Your implementation is NOT accepted yet. Keep all three commits and add fixes on the same worktree/branch. No push, main merge, deployment, credentials, production/provider requests, configuration changes or nested Workers. File ownership and safety constraints from the implementation spec remain. This is the first concrete review/fix round. Implement and test these verified source findings; do not merely update the report or weaken tests.

## R1 P0: token reuse omits credential and exact authority

resource.go derivedGrantToken includes only resource, principal type/id, issuer tenant, operation, clock. It omits CredentialKeyID, selected owner/document/KB, lifecycle/content. reuseOrCreateDerivedGrant only compares resource and principal, not the omitted evidence, and does not revalidate an existing row. One user using Key A and Key B (or an unkeyed Web session) receives the SAME token, recorded under the first credential; revoking B then does not invalidate the link returned to B. Changed content/owner can also keep returning an already invalid old token.

Hash a canonical complete server-owned authority into token derivation and require exact equality plus current revalidation before reusing either the initial row or race winner. Tests MUST cover same user/different keys, Web vs keyed, old-document/content vs new, and shared-resource origin changes within one fixed window. New authorization cannot repurpose the old token; fresh authorized rendering must produce a usable fresh link.

## R2 P0: Web message/temp issuance and redemption bypass ownership and revocation

asset_grant_authority.go issueWebAuthority handles message/temp by liveMachineOwner + reference check; it never requires memberActive or checks that the issuer can access the session. asset_grant_revalidation.go revalidateWebIssuer has the same shortcut. liveMachineOwner only verifies message -> session exists in RESOURCE tenant (not issuer access), or temp row exists/status/expiry. It does not compare sessions.user_id with the real issuer's principal/storage identity, and temp check omits deleted_at and session access. A known foreign resource handle can mint across users/tenants, and a removed member's non-knowledge link remains readable.

Reuse the current session/message/temp access policy and exact principal/session binding at BOTH issuance and redemption; never substitute existence/tenant equality for authority. Account for message provenance/source restrictions and current resource content. Add negative tests for same-tenant other user, foreign-tenant session, removed membership, session ownership change, deleted temp, expired temp, detached/changed content and denied origin; retain positive legitimate owner/IM/temp cases.

## R3 P0: redemption does not reconstruct the persisted Web principal

RevalidateIssuedGrant wraps context.WithoutCancel(ctx), retaining anonymous or arbitrary requester values. It sets execution tenant; revalidateWebIssuer sets only WithCaller. It never sets the persisted Principal or UserIDContextKey. types.PrivateKBReadUser requires all of user key, Caller and Principal to agree. Therefore a legitimate private document link from its current owner cannot redeem anonymously, and future DocumentReader/source policies see the wrong request principal. Public fixture success does not prove this path.

Build a fresh server-side issuer context from persisted evidence, stripping incoming identity/key/legacy/portal authority and preserving request cancellation. Recheck the real persisted identity/credential before granting anything. Test actual anonymous HTTP /r/ for a PRIVATE KB owner and Personal Key; revoked owner/key must deny. A requester-supplied context for someone else must neither block a legitimate issuer nor authorize an unauthorized one. Do not use context.WithoutCancel to discard HTTP cancellation and continue expensive checks.

## R4 P0: machine policies are reimplemented incompletely

liveMachineIssuer API branches check only key id/tenant/not-revoked/not-expired. authorizedKnowledgeBaseForMachine returns true for API/IM/embed. That ignores live API capabilities, key scope/KB allowlist/owner restrictions, and current IM/embed agent knowledge selection. machineIssuerReachesKnowledgeBase then grants every same-tenant KB and uses share alone cross-tenant. Machine knowledge reads also skip existing DocumentReader policy. Session issuer ownership for IM/embed/temp needs the full principal, not channel existence only.

Use the existing operation/credential/channel/endpoint/session policy adapters and current owner restrictions. Test API key retains liveness but loses read capability/KB scope, IM/embed loses selected agent KB, endpoint tool/scope changes, same-channel other visitor, private/document-policy deny, and normal positive cases. No second parallel permission hierarchy or synthetic Web user.

## R5 P0: application presigned/provider fallback remains unchanged

git diff 3c37a227e..0c219d784 -- internal/router/files.go internal/application/service/file/resource_catalog.go is EMPTY. Existing application /api/v1/files/presigned HMAC route has tenant/expiry and lifecycle/source gate, but still lacks issuer authority; member/key/share revocation does not retract it. The report incorrectly calls this APPLICATION route a provider-native irretractable URL. Also GetFileURL still falls back to provider-native 24h URLs for formal assets when external URL is unset/raw path.

Implement protected application issuance/redemption for formal knowledge assets, including existing historical application HMAC links lacking issuer provenance. Do not claim an unchanged lifecycle gate solves member/key withdrawal. Preserve normal rendering by re-minting an authorized protected URL, not by disabling file/KB access. True already delivered storage-native URLs are the residual TTL limitation, distinct from server-handled application links. Add route and file-service regressions for both externalURL configured and unset cases.

## R6 P0 operation distinction

Every authority is ResourceRead, even ResourceRelationSourceFile/original-file bindings. Denying a row whose operation='download' does not preserve the existing rule that downloading original files requires stronger rights than reading embedded images/text. Resolve exact permitted origin/operation server-side; validate it through the current operation authorizer on issuance/redemption. Test Viewer embedded image allowed where existing policy permits, Viewer original-file denied, authorized Editor original download allowed, no ResourceRead token escalation.

## R7 startup wiring likely fails before dependencies are registered

New container.Invoke at the NewResourceCatalog registration eagerly constructs AssetResourceAccessLoader -> PortalMCPKnowledge. NewPortalPersonalKnowledge requires TenantStoreOwnership, but NewVectorStoreRepoOwnership is registered immediately AFTER this Invoke. Dig cannot resolve a provider not yet registered. Windows link failure means this was never proven as a successful application graph.

Move wiring to a correctly ordered phase/decorator after all required providers, without introducing a dependency cycle or a live unwired-catalog interval. Add/retain real TestBuildContainerDependencyGraph coverage in both Lite/Redis composition. Coordinator will run native Linux. Do not assert Invoke existence is proof of working DI.

## Validation / handback

Do not alter tests by setting source files aside and call the original package PASS. Report modified-harness experiments as PARTIAL, and retain exact failing test names/reasons rather than attributing all 30 failures to environment without evidence. Run focused tests against the complete package if possible, gofmt and configured lint. Linux/PG/container and real E2E remain Coordinator-owned and NOT_RUN until executed. PostgreSQL subcase skips are not PASS.

Add coherent local follow-up commits, then report exact revisions, failing-then-passing behavioral tests, every unresolved path and compatibility limit. Scope is the existing P0 grant-authority fix, not P1 ACL UI or a new permissions framework.
