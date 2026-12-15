# KnowHub Cross-Workspace Web QA Access Design

## 1. Purpose and PR-1 Foundation Scope

This document defines the authorization foundation for KnowHub cross-workspace interactive Web QA.

**Included in Foundation PR-1:**
- Typed request contract `types.KnowledgeScope` (`internal/types/knowledge_scope.go`) and tests.
- Server-side workspace resolver `access.WebWorkspaceAccessResolver` and immutable grant `access.WebWorkspaceAccess` (`internal/application/access/web_workspace.go`) and tests.
- This design and integration specification (`docs/design/cross-workspace-web-access.md`).

**Explicitly excluded from PR-1 (no changes):**
- Existing QA handlers, `QARequest`, retriever wiring, or HTTP routes.
- Personal MCP (`PortalMCPResolver`, 8443, Python MCP).
- Authentication/model configuration, database schema/migrations, or deployment configuration.

---

## 2. Core Security Principle: Reuse Existing Engines, Never Parallelize Document ACLs

The codebase already has production-hardened document and retrieval authorization primitives in `internal/application/access`:
- `DocumentReader` (`document_access.go`): live per-document read/search/file authorization, `EnterprisePolicy` checks, `DocumentSubjectGrant` checks, `SourceACLState` checks, and `ReadText` chunk filtering.
- `DocumentReadScope` (`document_read_scope.go`): request-scoped live document read grants where an empty scope is `DENY_ALL` (never legacy `ALL`) and `GuardDocumentReadQuery` enforces tenant/KB/grant validation.
- `LiveDocumentBaseVerifier` (`document_base.go`): live re-verification of membership, key scope, KB state, and `ResolveKB`.
- `AuthorizedDocumentSet` / `CheckDerivedSources` (`document_filter.go`): `DocumentFilter` explicit allow-set containment (`Constrain`) where empty/unsupported filters fail closed (`ErrDocumentFilterDenied`), plus derived-source verification.
- `PortalMCPResolver` (`portal_mcp.go`): Personal MCP resolution combining `PrincipalWebUser` + `APIKeyScopeUserMCP` + `EnterprisePublicReader` + `DocumentReader`.

**Key separation rule:**
- `PortalMCPResolver` and `LiveDocumentBaseVerifier.PrivateWorkspaceContext` exist for **Personal MCP** (`APIKeyScopeUserMCP` credentials, Portal public defaults, and legacy MCP caller-tenant switching).
- Interactive Web QA MUST NOT reuse `PrivateWorkspaceContext` (which rewrites `Caller.TenantID` and requires `APIKeyScopeUserMCP`), MUST NOT mint synthetic API keys, and MUST NOT fall back to `CanAccessAllTenants`, `IsSystemAdmin`, `kb_shares`, `SharedAgent`, or Portal public policies.
- `WebWorkspaceAccess` only resolves **authorized workspaces** for an authenticated Web user. It does **not** authorize knowledge bases or documents and does **not** replace `ResolveKB`, `DocumentReader`, `DocumentReadScope`, or `DocumentFilter`.

---

## 3. Request Contract: `types.KnowledgeScope`

`KnowledgeScope` declares the client's desired workspace scope and optional KB filter:

```go
type KnowledgeScope struct {
    Mode             KnowledgeScopeMode `json:"mode"`
    TenantIDs        []uint64           `json:"tenant_ids,omitempty"`
    KnowledgeBaseIDs []string           `json:"knowledge_base_ids,omitempty"`
}
```

### Modes & Fail-Closed Rules
1. `nil` `*types.KnowledgeScope` (**explicit legacy**):
   - Indicates a legacy single-workspace request (before cross-workspace scope was adopted).
   - MUST NOT silently expand to `all_accessible_workspaces`.
   - `WebWorkspaceAccessResolver.Resolve(ctx, nil)` resolves ONLY `Caller.TenantID` with `IsLegacy() == true`.
2. Non-nil `&types.KnowledgeScope{}` with empty or unknown `Mode`:
   - Fails closed (`ErrInvalidKnowledgeScope` / `ErrForbidden`). Never falls back to legacy or `all_accessible_workspaces`.
3. `current_workspace`:
   - Authorizes ONLY `Caller.TenantID`.
   - Non-empty `TenantIDs` is rejected to prevent client expectation mismatch.
4. `all_accessible_workspaces`:
   - Authorizes every active workspace (`Tenant.Status == "active"` and not soft-deleted) in which the user holds a live active `TenantMember` row (`Status == "active"`, not soft-deleted, valid role).
   - Non-empty `TenantIDs` is rejected.
5. `selected`:
   - Requires non-empty `TenantIDs` (empty/nil fails closed).
   - Rejects zero IDs (`0`), duplicate-inflated oversize requests (checked against `MaxKnowledgeScopeTenants = 128` prior to deduplication), and invalid `KnowledgeBaseIDs` (empty, untrimmed whitespace, control chars, or `> MaxKnowledgeScopeKnowledgeBases = 256`).
   - **All-or-nothing without metadata leakage:** if ANY requested `tenant_id` is unauthorized, missing, disabled, soft-deleted, or has a non-active membership, `Resolve` rejects the ENTIRE selection with the same opaque `ErrForbidden`, revealing no workspace existence, name, or status.
6. `knowledge_base_ids` (**filter only**):
   - Optional across all modes.
   - Stored as an owned immutable filter copy on `WebWorkspaceAccess`. It grants **no** KB or document access by itself.

---

## 4. Workspace Resolution: `access.WebWorkspaceAccessResolver`

### Collaborators (Server-Side Injected Only)
`WebWorkspaceAccessResolver` accepts three narrow interfaces directly satisfied by existing services (`interfaces.UserService`, `interfaces.TenantMemberService`, `interfaces.TenantService`) without client-controlled policy selectors:
- `WebUserLookup`: `GetUserByID(ctx, id)`
- `WebMembershipLookup`: `GetMembership(ctx, userID, tenantID)`, `ListByUser(ctx, userID)`
- `WebTenantLookup`: `GetTenantsByIDs(ctx, ids)`

### Mandatory Security Gates at Every `Resolve` / `Revalidate`
1. **Authenticated Web Principal & Immutable Caller:**
   - `PrincipalContextKey` MUST exist with `PrincipalWebUser`, non-empty trimmed non-synthetic ID, matching `CallerFromContext(ctx).UserID`, `UserIDContextKey` (if set), and `UserContextKey` (if set).
   - `Caller.TenantID` MUST be non-zero and `Caller.Role` MUST be valid.
   - `Caller` is captured by value and NEVER mutated on `ctx` or replaced by a target workspace's tenant/role.
2. **Zero API Key Credentials:**
   - Any presence of `TenantAPIKeyScope` (including `APIKeyScopeUserMCP`, `APIKeyScopeTenant`, `APIKeyScopePlatform`) or `AuditAPIKey` is rejected with `ErrForbidden`.
3. **Live User, Live Current Membership, Live Workspace:**
   - User must exist, match `Principal.ID`, have `IsActive == true`, and not be soft-deleted (`!DeletedAt.Valid`).
   - Current workspace (`Caller.TenantID`) MUST itself have an active `TenantMember` row (`Status == "active"`, `!DeletedAt.Valid`, valid `TenantRole`) and an active non-deleted `Tenant` — even when `mode == selected` targets other workspaces `[B, C]` or `mode == all_accessible_workspaces`.
   - Every selected workspace in `selected` must have an active membership and active non-deleted `Tenant`.
   - `all_accessible_workspaces` excludes any inactive/deleted secondary membership or disabled/deleted secondary tenant, while failing closed if the current workspace is invalid.
4. **Immutability & Read-Only Contract:**
   - `WebWorkspaceAccess` owns defensive copies of all slices (`TenantIDs()`, `Workspaces()`, `KnowledgeBaseFilter()`).
   - `WebWorkspaceAccess` is strictly read-only (`ReadOnly() == true`) and does NOT populate `KBGrantsContextKey` or mint write permissions.
   - `Context(ctx)` attaches `WebWorkspaceAccess` under `types.WebWorkspaceAccessContextKey` without changing `Caller` or `TenantIDContextKey`. The integration explicitly carries this immutable grant and `types.WebKnowledgeAccessContextKey` through `CloneContext`; both still require live revalidation.
   - `Revalidate(ctx)` verifies principal/caller/no-API-key parity and re-runs `Resolve` against live stores, failing closed if any original grant is revoked, deactivated, or changes role. New memberships do not widen the immutable in-flight selection and take effect on the next round. Repository ordering is not an authorization rule.

---

## 5. Future Integration Requirements (Subsequent PRs)

When connecting QA handlers and retrieval pipelines in follow-up PRs, enforce the following boundary sequence:

1. **Request & Admission Boundary (`QARequest` / HTTP QA Handler):**
   - Add `KnowledgeScope *types.KnowledgeScope` to `QARequest` and request DTOs.
   - An omitted field MUST bypass the new resolver and preserve the complete existing legacy behavior, including existing org/Agent shares. `Resolve(ctx, nil)` is only a conservative foundation helper; it is not a replacement for the legacy QA resolver. Validate non-nil scopes via `KnowledgeScope.Normalize()`.
   - Resolve `wsAccess, err := wsResolver.Resolve(ctx, req.KnowledgeScope)` at request admission before enumerating KBs, querying vectors/chunks, or invoking models.
   - Attach via `ctx, err = wsAccess.Context(ctx)` without rewriting `Caller`.

2. **Per-Workspace Execution Isolation (Preserving Immutable `Caller`):**
   - Iterate `wsAccess.Workspaces()` and derive a per-workspace execution context with `types.WithExecutionTenant(ctx, grant.TenantID())`.
   - Never call `LiveDocumentBaseVerifier.PrivateWorkspaceContext` or rewrite `Caller.TenantID`/`Caller.Role`.
   - Before every KB/document read and before returning/streaming buffered output, call `wsAccess.Revalidate(ctx)` (and `DocumentReadScope.Validate` / `RetainForOutput` where document read scope is active).

3. **KB Enumeration & Filtering:**
   - Only enumerate KBs belonging to workspaces in `wsAccess.TenantIDs()`.
   - If `wsAccess.HasKnowledgeBaseFilter()` is true, intersect candidate KBs with `wsAccess.AllowsKnowledgeBaseFilter(kb.ID)` **and** verify every matched KB exists in an authorized workspace (an unmatched explicit KB ID in a disallowed workspace must never leak or bypass).
   - Run KB access checks (`ResolveKB` with `shares = nil, agents = nil` unless an explicitly separate org-share policy is active, and respecting `kb.PrivateOwnerID == caller.UserID` for private KBs) for each candidate KB. Note: `WebWorkspaceAccess` grants **no** cross-workspace org share (`kb_shares`) or shared-agent (`SharedAgent`) access.

4. **Document ACL Mapping (`all` / `explicit` / `none`) & `DocumentReadScope`:**
   Future per-KB / per-document Web ACL policies map directly onto the existing `DocumentReader` / `DocumentReadScope` / `DocumentFilter` mechanisms without building a second authorization engine:
   - **`all`**: Whole-KB readable documents for the workspace member (subject to private owner checks, enabled/parsed state, and future KB-level `all` ACL policy). Materialized as explicit authorized document IDs in `DocumentReadScope` (never relying on legacy empty `KnowledgeIDs` meaning unrestricted).
   - **`explicit`**: Per-document allow-list (mapped to `DocumentSubjectGrant` / explicit document ACL entries). Materialized as an explicit `AuthorizedDocumentSet` (`DocumentReadScope` grants) and constrained at retrieval time via `AuthorizedDocumentSet.Constrain(..., supportsPreFilter)` (`DocumentFilter`), which fails closed (`ErrDocumentFilterDenied`) if pre-filtering is unsupported or the allow-set is empty/oversized.
   - **`none`**: Zero-value `DENY_ALL`. Represented by an empty `DocumentReadScope` (whose documented contract is `DENY_ALL`, never legacy `ALL`) or empty `AuthorizedDocumentSet`. Any retrieval/read attempt under `none` MUST fail closed before querying chunks or calling Rerank/LLM.

5. **Source Closure Rules for Derived Artifacts (Wiki, FAQ, Graph, Summary, Cache):**
   Reuse existing `CheckDerivedSources` (`internal/application/access/document_filter.go`), `BuildDerivedText` / `DerivedText` (`internal/application/access/document_resources.go`), and `WikiPageLineage` / `WikiVerifiedReadGuard` (`internal/types/wiki_source_lineage.go`, `internal/types/wiki_verified_read.go`) semantics:
   - Any derived artifact (Wiki page, generated summary, knowledge graph node/edge, FAQ entry, or cached synthesis) MUST have a complete, verifiable input source closure (`source_ids` / `WikiPageLineage` / `DerivedText.sources`), not merely cited snippets.
   - Before a derived artifact can be retrieved, ranked, or passed to an LLM in Web QA, **every** source document in its full closure MUST pass live workspace membership + KB + document ACL (`all` or `explicit`, never `none`) via `CheckDerivedSources` and `DocumentReader` revalidation.
   - Missing, partial, unattributed, or revoked source provenance in the closure MUST fail closed (`ErrDocumentFilterDenied` / `ErrForbidden`). Historical/cached derived content MUST NOT survive revocation of any underlying source document.
   - For text passed out of retrieval to Rerank/LLM, continue applying `SafeDocumentText` / resource-link containment and `WithDocumentReadOutput` / `RetainForOutput` invariants where applicable.
