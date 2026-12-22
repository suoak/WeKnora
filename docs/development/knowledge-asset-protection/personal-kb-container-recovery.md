# Personal-space knowledge base recoverable container deletion

Status: implementation complete on `fix/personal-kb-recyclable-delete`, ready for
coordinator-arranged independent review. Local SQLite/unit validation passed and the
Linux CI workflows (including real PostgreSQL 17 migrations/triggers for
`TestPersonalKB.*Postgres` and `Wiki recovery regressions`) passed on the head commit.
Browser acceptance has not been run.
Initial baseline: `origin/main` `d23660f42003842a3d9b86cc9f320ea4bf4eb736` (PR #646 merged).
Current branch base after fast-forward integration: `a42f185ae51f85b1cb4c323407c3f0ca50f7b8e9` (PR #645 merged).
Migration numbers re-checked on current `origin/main`: PostgreSQL latest remains 3073 and
SQLite latest remains 3072, so this change uses PG 003074 and SQLite 003073 without a
conflict. The unpublished D1 managed-Feishu draft was not touched.
This document is the qualification matrix required before implementation. It is
not a claim of independent review, production migration, deployment or merge.

## Validation evidence (2026-12-22)

- Local `internal/router` `TestPersonalKB.*SQLite` (real migrated SQLite schema,
  Nth-document trash rollback, restore retry, protection matrix, 200 limit, prior trashed
  exclusion, empty container, restore window expiry, revocation): pass.
- Local `internal/database` migration governance/numbering/SQLite schema tests: pass.
- Local `internal/handler` `TestPersonalKB|TestGovernedKBDelete`: pass.
- Local `internal/types` audit action wire values: pass.
- Local `internal/assetlifecycle/recycle` selected invariant tests: pass.
- Local frontend `knowledgeAssetErrors.test.ts` (reason extraction/localization/no
  approval text): pass.
- GitHub Actions `.github/workflows/personal-kb-container-recovery.yml` on the head
  commit (`c75afe73a`): pass — runs migration governance, asset lifecycle package tests,
  `go test ./internal/router -run '^TestPersonalKB'` against a disposable PostgreSQL 17
  service with `REQUIRE_PERSONAL_KB_POSTGRES=1` (real PG migrations/triggers and SQLite),
  and handler tests. All 35 branch workflows passed on the same commit, including
  `Go Lint` and `Wiki recovery regressions` (which needs PG migration version updated
  from 3073 to 3074).
- Browser acceptance was not run locally or in CI; it is a remaining acceptance item.

## 1. Problem and root cause

- `assetDestructiveOperationUnavailable()` (`internal/application/service/asset_composition.go:53-58`)
  returns HTTP 409/code 1005 with the blanket approval wording for governed
  whole-KB, clear-contents and workspace deletion.
- `knowledgeBaseService.DeleteKnowledgeBase` immediately returns that error when
  `assetsGoverned` is true (`internal/application/service/knowledgebase.go:747-750`).
- `KnowledgeBaseHandler.DeleteKnowledgeBase` wraps every service error with
  `NewInternalServerError(err.Error())` (`internal/handler/knowledgebase.go:914-917`),
  turning the 409 conflict into a 500 (1007) whose message contains the technical
  `error code: 1005` wrapper. The frontend renders `e?.message` directly.
- There is only per-document recoverable trash/restore (`knowledge_trash_records`,
  `recycle.Store`). Whole-KB deletion had no durable KB container record, no
  personal qualification grant, and no KB restore transaction. Per-document
  restore requires the parent KB to be visible (`knowledge_bases.deleted_at IS NULL`),
  so deleting the KB first could not be restored.
- This change adds a dedicated, server-qualified personal-container path. It does
  not enable clear contents or workspace deletion, and does not relax the
  existing blanket protection for organization/shared/published/core/source
  assets or `AdmitP0` thresholds for ordinary document batches.

## 2. Home pointer (`users.tenant_id`) audit

Source paths that create/read/write `users.tenant_id`:

| Path | Source evidence | Effect / qualification consequence |
|---|---|---|
| Public registration `create_personal` | `internal/application/service/user.go:196-235`; `internal/handler/auth.go:115-148` | Creates tenant and sets `user.TenantID` to it, bootstraps Owner (`user.go:247-266`). Only mode that creates a fresh home workspace for the registering user. |
| Tenantless registration / SourceID JIT / OIDC provisioning | `user.go:184-187`, `sourceid_jit.go:58-90`, `user.go:965-1005` | User row starts with `tenant_id = NULL` (0). No home proof until adoption. |
| Invitation adoption for tenantless user | `internal/handler/tenant_invitation.go:582-589, 658-665`, `399-406`; `auth_register_by_invite.go:199-215`; `user.go:1207-1255` | Writes `tenant_id` when it is 0. A tenant adopted through an invitation is not treated as personal. |
| Stale-home cleanup / member removal | `user.go:1183-1205`; `application/service/tenant_member.go:432-455` | Can set `tenant_id` to NULL when membership is gone. Qualification always re-reads live rows. |
| Token tenant switching | `user.go:1446-1518`; `internal/middleware/auth.go:916-917`; frontend `useHomeTenant.ts` | JWT claim / `LastActiveTenantID` preference only; does not rewrite `users.tenant_id`. |
| Generic `UpdateUser` | `application/service/user.go:744-746`; `application/repository/user.go:129-143` | Persists the whole user row (including home pointer) outside a dedicated home-pointer invariant. |
| Operator account preparation | `internal/accountprep/prepare.go:215-238, 336-339` | Operator-only fixture command can restore/assign home. Not a runtime grant; excluded by the strict membership/invitation history checks below. |
| Ownership/role changes | `application/service/tenant_member.go:309-357, 400-470`; repo `DemoteOwnerAtomically` / `RemoveOwnerAtomically` | Last-owner guarded. No dedicated ownership-transfer endpoint was found; membership history and sole-active-Owner checks fail closed on any history. |

Conclusion: `users.tenant_id` is the system home pointer used consistently by
auth/navigation, but it is not literally immutable in every code path. Therefore
the grant does not trust the pointer alone, or a name/single-member heuristic.
It requires the live home pointer plus strict tenant membership/invitation
history and absence of all organization/sharing/publication relations.

## 3. Trusted qualification matrix

All checks run server-side against live rows; no client-supplied personal flag,
tenant name, role display text, or single-member guess is admitted. The final
transaction repeats the checks under locks and compares an exact qualification
digest (owner, tenant, KB identity/version, active document set and manifests).

| Fact | Required to qualify | Evidence source (live tables) | Fail-closed reason when not met |
|---|---|---|---|
| Caller identity | Live active Web user principal, non-synthetic, caller matches principal; credentials (when keyed) live | `users`, `PrincipalFromContext`, `TenantAPIKeyScope` (Personal MCP key policy) | Unauthorized/forbidden (`access.ErrUnauthorized`/`ErrForbidden`) |
| Home workspace | `users.tenant_id == knowledge_base.tenant_id`; tenant active/not deleted | `users.tenant_id`, `tenants` | `not_personal_home` |
| Sole active Owner | Exactly one `tenant_members` row for the tenant including soft-deleted history; caller active Owner | `tenant_members` (unscoped count/history) | `not_sole_personal_owner` |
| No adoption / transfer | No accepted or caller-targeted invitation row for the tenant; no prior membership row | `tenant_invitations` | `ambiguous_home_ownership` |
| Personal KB ownership | `knowledge_bases.creator_id == caller`, not temporary, type `document`; if `feishu_private_kbs` marker exists its owner is caller; KB alive and `deleted_at IS NULL` | `knowledge_bases`, `feishu_private_kbs` | `not_kb_creator`, `other_private_owner`, `unsupported_kb_type` |
| No organization relation | No `organization_tenant_members` for tenant; no live organization owned by tenant; no join requests for tenant | `organization_tenant_members`, `organizations.owner_tenant_id`, `organization_join_requests` | `organization_workspace` |
| No sharing | No `kb_shares` row for the KB (including soft-deleted history); no `agent_shares` row for the tenant; no custom agent config referencing the KB; no `feishu_sharing_approvals` row for the KB | `kb_shares`, `agent_shares`, `custom_agents.config`, `feishu_sharing_approvals` | `shared_kb_or_agent` |
| No publication or machine exposure | No published/archived `tenant_portal_configs` for tenant; no `kb_publication_policies`; no `enterprise_space_policies`; no `knowledge_access_policies` for any KB document; no workspace MCP endpoint referencing the KB or accepting all KBs; no embed channel or builtin agent exposing all workspace KBs | `tenant_portal_configs`, `kb_publication_policies`, `enterprise_space_policies`, `knowledge_access_policies`, `mcp_endpoints`, `embed_channels`, `custom_agents` | `published_or_policy_bound` |
| No managed source | No `data_sources` bound to the KB; no `feishu_legacy_resources`/`feishu_personal_imports` for KB documents; document metadata has no `datasource_id`/`external_id`/`sink_external_id`; channel is empty/`web`/`api`/`browser_extension` | `data_sources`, `feishu_legacy_resources`, `feishu_personal_imports`, `knowledges.metadata/channel` | `managed_or_protected_source` |
| No core protected policy | `knowledge_asset_policies` absent or `core_protected=false` and valid settings; no `document_subject_grants` row; `metadata.submitter.user_id` absent or equal to caller (non-object values fail closed); no foreign `knowledge_historical_attributions` owner | `knowledge_asset_policies`, `document_subject_grants`, `knowledges.metadata.submitter`, `knowledge_historical_attributions` | `core_protected_or_other_owner` |
| Document boundary | Active document count <= 200 (0 is allowed); no document with `parse_status='deleting'` or non-active lifecycle state | `knowledges`, `knowledge_asset_lifecycles` | `document_limit_exceeded`, `deleting_in_progress`, `lifecycle_conflict` |
| Prior trashed children | Prior trashed documents are excluded from the container manifest and are never restored by container restore | `knowledges.deleted_at`, `knowledge_trash_records`, `knowledge_asset_lifecycles` | Excluded, not revived |
| Other live KBs in home | Any other live KB in the home tenant must also be creator-owned by the same caller; a single-member tenant with foreign KBs fails closed | `knowledge_bases.tenant_id/deleted_at/creator_id` | `not_sole_personal_owner` |

Qualification produces a server-side grant bound to: tenant, KB id, owner id,
KB `updated_at`, active document IDs, each document `updated_at`/lifecycle
version/manifest digest, and policy restore window. A request cannot supply this
grant or a personal boolean. Trash/restore revalidates it inside the final
transaction.

## 4. Operation and protection boundary

- **Trash**: choose active docs in the qualified KB (max 200), verify each
  document manifest/file receipt outside the final DB lock, then in one DB
  transaction re-lock user/member/KB/docs, revalidate qualification, call the
  existing per-document recycle store for every document in the same transaction,
  write `knowledge_base_trash_records` (snapshot, exact doc record IDs/manifest,
  qualification digest), soft-delete the KB with exact CAS timestamp, write
  per-document/container audit and task fences. Any failure rolls all back.
  No bytes/chunks/Wiki bodies are physically deleted.
- **Restore**: durable `restoring` state is committed first (KB stays
  `deleted_at IS NOT NULL`, docs become lifecycle `restoring`). File/index/
  permission preflight runs outside broad locks. The final transaction re-locks
  and rechecks current qualification/window/rows/manifests, publishes the KB
  (`deleted_at=NULL`) only inside that transaction, calls `FinishRestore` for
  documents bound to this container record, reconciles Wiki holds, audits and
  marks the container restored. Failure leaves `restoring` invisible state and
  records bounded retry evidence; no false success.
- **Windows**: existing `assetlifecycle.Policy.RestoreWindowAt` applies. Employee
  window requires the current qualified personal owner; admin window requires
  live enterprise restore admin; expired/disposition is denied. No durations are
  invented in UI.
- **Unaffected guards**: `AdmitP0`, document count/ratio thresholds for normal
  document trash, organization/shared/published source/managed Feishu paths,
  clear-contents and workspace deletion remain rejected under the original
  rules. Personal container exemption is only for this reviewed operation.
