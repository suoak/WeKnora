# Cross-Workspace Web QA UI Design

## 1. Scope & Goals

This document specifies the frontend UI and state-lifecycle implementation for cross-workspace Web QA, matching the backend `types.KnowledgeScope` contract (`internal/types/knowledge_scope.go`) and consuming the authenticated member catalog endpoint (`GET /api/v1/sessions/knowledge-scope/catalog`).

Owned artifacts:
- `frontend/src/types/knowledgeScope.ts` (+ `knowledgeScope.test.ts`), `frontend/src/utils/webKnowledgeScopeSubmission.ts` (+ `webKnowledgeScopeSubmission.test.ts`)
- `frontend/src/api/chat/knowledgeScopeCatalog.ts` (+ `knowledgeScopeCatalog.test.ts`)
- `frontend/src/stores/knowledgeScopeCatalog.ts`
- `frontend/src/stores/knowledgeScopeSession.test.ts`
- `frontend/src/stores/settings.ts`, `frontend/src/stores/menu.ts`, `frontend/src/stores/auth.ts`
- `frontend/src/api/chat/streame.ts`, `frontend/src/api/chat/steer.ts`
- `frontend/src/components/WorkspaceScopeSelector.vue` (+ `WorkspaceScopeSelector.test.mjs`), `frontend/src/components/Input-field.vue`
- `frontend/src/components/MentionSelector.vue`, `frontend/src/types/mention.ts`
- `frontend/src/views/creatChat/creatChat.vue`, `frontend/src/views/chat/index.vue`
- `frontend/src/utils/referenceSources.ts` (+ `referenceSources.test.mjs`), `frontend/src/composables/useCitationPopover.ts`, `frontend/src/composables/useChatCitationPopover.ts`, `frontend/src/components/ChatCitationFloat.vue`, `frontend/src/components/css/chat-citations.less`, `frontend/src/components/ChatReferencesDrawer.vue`, `frontend/src/components/ChatReferenceSourceView.vue`, `frontend/src/views/chat/components/docInfo.vue`
- Locale bundles in `frontend/src/i18n/locales/{en-US,zh-CN,ja-JP,ko-KR,ru-RU}.ts`

---

## 2. Typed KnowledgeScope & Membership Validation

### Contract (`frontend/src/types/knowledgeScope.ts`)

```ts
type KnowledgeScopeMode =
  | 'all_accessible_workspaces'
  | 'current_workspace'
  | 'selected';

interface KnowledgeScope {
  mode: KnowledgeScopeMode;
  tenant_ids?: number[];
  knowledge_base_ids?: string[];
}
```

Validation invariants mirror `internal/types/knowledge_scope.go`:
- Limits: `MAX_KNOWLEDGE_SCOPE_TENANTS = 128`, `MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES = 256`, `MAX_KNOWLEDGE_SCOPE_ID_LENGTH = 128`.
- `selected` requires non-empty `tenant_ids`; zero or negative `tenant_id` values fail closed; empty or whitespace-padded KB IDs fail closed.
- `all_accessible_workspaces` and `current_workspace` forbid non-empty `tenant_ids`.
- `cloneKnowledgeScope` prevents aliasing mutations between snapshots and store refs.

### Strict Membership Enforcement (No Synthesized Fallbacks)

- Active workspace memberships come **exclusively** from `authStore.memberships` (`/api/v1/auth/me` via `normalizeActiveMemberships`).
- The UI **never** synthesizes memberships from `currentTenantId` / `currentTenantRole` (because `effectiveTenantId` could represent an admin override/non-member workspace in legacy contexts).
- If `authStore.memberships` is empty on an authenticated Web QA action, callers trigger `authStore.ensureAuthMe()` first and fail closed (`no_active_memberships`) if still empty.
- `validateKnowledgeScopeAgainstMemberships` fails closed if:
  - `mode === 'current_workspace'` and `currentTenantId` is not an active membership (`current_workspace_not_member`), or
  - `mode === 'selected'` and **any** element in `tenant_ids` is absent from active memberships (`unauthorized_workspace` — stale/revoked workspaces produce a validation error rather than silently dropping to remaining workspaces).

---

## 3. Authenticated Scope Catalog Contract & Fail-Closed Behavior

### Endpoint (`frontend/src/api/chat/knowledgeScopeCatalog.ts`)

- Route: `GET /api/v1/sessions/knowledge-scope/catalog` (never `portal` or `spaces`, never switches management `X-Tenant-ID`).
- Response payload:
  ```json
  {
    "workspaces": [
      {
        "tenant_id": 1,
        "tenant_name": "Workspace A",
        "knowledge_bases": [
          {
            "id": "kb-1",
            "name": "Engineering Docs",
            "type": "document",
            "tenant_id": 1,
            "capabilities": { "vector": true, "keyword": true, "wiki": false, "graph": false, "faq": false },
            "indexing_strategy": { "vector_enabled": true, "keyword_enabled": true, "wiki_enabled": false, "graph_enabled": false }
          }
        ]
      }
    ]
  }
  ```
- Optional `capabilities` / `indexing_strategy` fields preserve existing `isKbCompatibleWithAgent` filtering semantics for builtin Wiki/Analyst/RAG agents across workspaces.
- Responses are held only in an in-memory Pinia store (`useKnowledgeScopeCatalogStore`) with explicit `verified` flag and `status: 'idle' | 'loading' | 'ready' | 'error'`. Because backend integration happens separately in `web-qa-integration`, the UI labels the catalog preview and does not present unverified endpoints as production-ready when unavailable.
- **Fail-closed send blocking**: Whenever `catalogStore.status !== 'ready'` (HTTP error, unimplemented route, malformed payload, or tenant ID mismatch) or `validateKnowledgeScopeAgainstMemberships` fails, `WorkspaceScopeSelector` displays an inline error with Retry, `.send-btn` is disabled, and `Input-field.vue` / `creatChat.vue` / `chat/index.vue` block sending (`sendMsg` / `handleSteerMsg`) instead of falling back to legacy unscoped or current-workspace requests.

---

## 4. Composer UI, Entrances, and Exclusions

### Entrance & Exclusion Rules

- Rendered inside `Input-field.vue` (`.control-left`) via `<WorkspaceScopeSelector v-if="!isExcludedLegacyScope">`.
- **Excluded (nil `knowledge_scope` preserved)**:
  - Public/hosted Embed chat (`EmbedChatCore.vue`, `embeddedMode = true`).
  - Locked embedded Wiki fixer (`WikiBrowser.vue` passes `:embeddedMode="true" agentId="builtin-wiki-fixer"`).
- **Normal Shared Agents (no nil fallback)**:
  - Selector renders locked `knowledgeScope.sharedAgentLocked` trigger and binds `knowledge_scope` to `{ mode: 'selected', tenant_ids: [sourceTenantId] }` (optionally narrowed by `knowledge_base_ids` inside the intersection).
  - Every normal Web `send`, `steer`, `retry`, `fork`, `rewind`, and session-creation `firstQuery` path preserves and submits `knowledge_scope`.
  - If `selectedAgentSourceTenantId` is invalid or outside the caller's active `/auth/me` memberships, the UI blocks before send visibly with zero catalog/KB/tag/file metadata expansion.
- **Preserved**:
  - Normal authenticated Web chat (`globalCreatChat`, `/platform/chat/:chatid`, `builtin-quick-answer`, `builtin-smart-reasoning`, builtin Wiki QA, builtin Analyst, custom/shared agents). Default Web mode for non-shared agents is `all_accessible_workspaces`.

### Resource Intersection & Isolation

When strict Web scope mode is active (`!isExcludedLegacyScope`, covering both own/builtin and normal shared agents):
- Selected KBs (`selectedKbs`), selected tags, selected files (`fileIdToKbId`), and `@mention` items (`@KB`, `@Tag`, `@File`) are resolved exclusively from `resolveCatalogWorkspacesForScope(...)` intersected with active memberships, `knowledge_base_ids`, and `agentKBSelectionMode` / `knowledge_bases` / `isKbCompatibleWithAgent`.
- **No non-member org-shared leakage**: `orgStore.sharedKnowledgeBases` and legacy `listKnowledgeBases({ agent_id })` unverified expansion are excluded from `selectedKbs`, `allSelectedItems`, `loadKnowledgeBases`, and `loadMentionItems`.
- At send time (`sendMsg` / `handleSteerMsg` / `creatChat.vue`), `prepareWebKnowledgeScopeForAction` validates memberships, source-tenant authorization, catalog readiness, and KB intersections before dispatching `startStream` / `steerSession` with `knowledge_scope`.

---

## 5. Session Lifecycle Without `localStorage` Contamination

- `settings.ts` stores `knowledgeScope` as a top-level Pinia state ref (never written to `WeKnora_settings` in `localStorage`).
- **New session / route leave**: Leaving `creatChat.vue` without creating a new session calls `settingsStore.resetKnowledgeScope()`, restoring `all_accessible_workspaces`.
- **Session hydration (`hydrateSessionInputState` / `applyLastRequestState`)**:
  - If `last_request_state.knowledge_scope` is present and valid, `settingsStore.knowledgeScope` hydrates to its cloned snapshot (snapshotting global state once for `restoreDefaultsIfSnapshotted`).
  - If `last_request_state` omits `knowledge_scope` (historical legacy session), it hydrates cleanly to `{ mode: 'current_workspace' }`.
  - If persisted `knowledge_scope` is malformed, `knowledgeScopeInvalidReason` records the validation failure so it fails closed rather than widening silently.
- **`firstQuery` handoff (`menu.ts`)**: `changeFirstQuery` carries `firstKnowledgeScope` in memory from `creatChat.vue` to `chat/index.vue` `onMounted` and clears it after dispatch.
- **Fork (`handleFork`)**: Captures `forkScopeSnapshot` and stashes it with `FORK_PREFILL_KEY` in `sessionStorage` (one-shot, cleared on `applyForkLanding`). Uses server `last_request_state.knowledge_scope` if present, or applies the stashed snapshot when absent.
- **Rewind (`handleRewind`)**: Preserves `preRewindScope` across history reload rather than resetting to `localStorage` defaults.
- **Steer / retry / `new_run` / auth retry**:
  - `SteerQueueItem` captures an immutable `knowledge_scope` clone at queue time (`handleSteerMsg`).
  - `steerSession`, `handleRetrySteer`, `handlePromoteSteer` (`new_run` fallback), and `flushSteerAfterTurn` all pass the captured `item.knowledge_scope` snapshot rather than re-reading mutable UI state.
  - `useStream().startStream` serializes the validated `knowledge_scope` once into `postBody`, so HTTP 401 refresh retries in `runStreamWithAuthRetry` preserve the exact payload.
- **Workspace switch / logout (`auth.ts`)**: `setSelectedTenant` and `clearSessionResourceCaches` invalidate the scope catalog store and reset `knowledgeScope`.

---

## 6. Cross-Workspace Reference Citations

`referenceSources.ts` and downstream reference components preserve and display `workspace_name` (or catalog-enriched workspace name by `tenant_id`/`knowledge_base_id`), `knowledge_base_name`, and document title when available:
- Inline hover float: `useCitationPopover.ts` / `useChatCitationPopover.ts` + `ChatCitationFloat.vue`
- Timeline citation card: `views/chat/components/docInfo.vue`
- References drawer & source viewer: `ChatReferencesDrawer.vue` + `ChatReferenceSourceView.vue`

Embedded views guard off catalog lookups, and existing chunk/document detail requests retain legacy endpoints without triggering workspace management switches.

---

## 7. Integration Status & Backend Coordination Notes

- Frontend unit tests, type-check, production build, and i18n/terminology audits run independently in this worktree without modifying foundation Go packages.
- **End-to-end QA & catalog live verification** requires the concurrent `web-qa-integration` backend changes (`GET /api/v1/sessions/knowledge-scope/catalog` with optional KB `capabilities`/`indexing_strategy`, `knowledge_scope` handling in `/api/v1/agent-chat` & `/api/v1/knowledge-chat`, and `last_request_state.knowledge_scope` persistence across chat/steer/fork/rewind).
