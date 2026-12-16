import {
  cloneKnowledgeScope,
  isLockedLegacyWebContext,
  knowledgeScopeValidationMessageKey,
  normalizeActiveMemberships,
  resolveCatalogWorkspacesForScope,
  resolveWebKnowledgeScopeForSubmission,
  validateScopeKbFilterAgainstCatalog,
  type ActiveWorkspaceMembership,
  type AgentScopeBoundary,
  type KnowledgeScope,
  type KnowledgeScopeCatalogKB,
  type KnowledgeScopeCatalogWorkspace,
  type KnowledgeScopeValidationErrorCode,
} from '@/types/knowledgeScope';
import {
  kbSatisfiesAgentRequirements,
  type ScopeCapabilities,
} from '@/utils/tool-capabilities';

export interface AgentConfigScopeShape {
  agent_mode?: string | null;
  kb_selection_mode?: string | null;
  knowledge_bases?: string[] | null;
  allowed_tools?: string[] | null;
}

export function catalogKbToScopeCapabilities(
  kb: Partial<KnowledgeScopeCatalogKB> | null | undefined,
): Partial<ScopeCapabilities> {
  if (kb?.capabilities) {
    return {
      vector: Boolean(kb.capabilities.vector),
      keyword: Boolean(kb.capabilities.keyword),
      wiki: Boolean(kb.capabilities.wiki),
      graph: Boolean(kb.capabilities.graph),
      faq: Boolean(kb.capabilities.faq),
    };
  }
  const s = kb?.indexing_strategy;
  return {
    vector: s ? Boolean(s.vector_enabled) : false,
    keyword: s ? Boolean(s.keyword_enabled) : false,
    wiki: s ? Boolean(s.wiki_enabled) : false,
    graph: s ? Boolean(s.graph_enabled) : false,
    faq: kb?.type === 'faq',
  };
}

/**
 * Converts an agent config into a strict KB-boundary filter intersecting
 * kb_selection_mode, knowledge_bases, and tool capability requirements.
 */
export function buildAgentScopeBoundary(
  agentConfig?: AgentConfigScopeShape | null,
  requireConfig = false,
): AgentScopeBoundary | null {
  if (!agentConfig) {
    return requireConfig ? { kbSelectionMode: 'none' } : null;
  }
  const kbMode = agentConfig.kb_selection_mode || 'all';
  const agentMode = agentConfig.agent_mode || '';
  const allowedTools = agentConfig.allowed_tools || [];
  const isKbCompatible = (kb: KnowledgeScopeCatalogKB): boolean =>
    kbSatisfiesAgentRequirements(catalogKbToScopeCapabilities(kb), agentMode, allowedTools);

  if (kbMode === 'none') {
    return { kbSelectionMode: 'none' };
  }
  if (kbMode === 'selected') {
    return {
      kbSelectionMode: 'selected',
      knowledgeBases: agentConfig.knowledge_bases || [],
      isKbCompatible,
    };
  }
  return {
    kbSelectionMode: 'all',
    isKbCompatible,
  };
}

export type WebScopeCatalogStatus = 'idle' | 'loading' | 'ready' | 'error';
export type WebScopeLoadMode = 'strict' | 'legacy' | 'stop';

export interface WebScopeKnowledgeBaseLoadOptions {
  isStrictNow: () => boolean;
  isSharedAgent: boolean;
  scopeValid: () => boolean;
  force?: boolean;
  catalogStatus: () => WebScopeCatalogStatus;
  ensureCatalogLoaded: (force?: boolean) => Promise<unknown>;
}

/**
 * Decides how loadKnowledgeBases should proceed after its own metadata await.
 * Capability is re-read live: a false flip during any await selects the legacy
 * own/org/shared-agent listing. A still-strict catalog error or loading state
 * stops fail-closed instead of falling back to legacy metadata or pruning.
 */
export async function resolveWebScopeKnowledgeBaseLoadMode(
  opts: WebScopeKnowledgeBaseLoadOptions,
): Promise<WebScopeLoadMode> {
  if (!opts.isStrictNow()) return 'legacy';
  const initialStatus = opts.catalogStatus();
  if (initialStatus === 'ready' && !opts.force) {
    // A known strict state fails closed without extra metadata queries.
    if (opts.isSharedAgent && !opts.scopeValid()) return 'stop';
    return 'strict';
  }
  if (initialStatus === 'error' && !opts.force) return 'stop';
  // Capability is unknown (idle/loading): learn it before applying strict
  // shared-agent validation, so a false rollout falls through to legacy.
  await opts.ensureCatalogLoaded(opts.force);
  if (!opts.isStrictNow()) return 'legacy';
  if (opts.isSharedAgent && !opts.scopeValid()) return 'stop';
  return opts.catalogStatus() === 'ready' ? 'strict' : 'stop';
}

export interface WebScopeMentionLoadOptions {
  isStrictNow: () => boolean;
  scopeValid: () => boolean;
  needsMemberships: boolean;
  ensureMemberships: () => Promise<unknown>;
  catalogStatus: () => WebScopeCatalogStatus;
  ensureCatalogLoaded: () => Promise<unknown>;
}

/**
 * Decides the @-mention KB source with live capability checks after the auth
 * and catalog awaits. Ready+false uses the legacy listing; enabled true keeps
 * strict catalog filtering; error/loading stops fail-closed.
 */
export async function resolveWebScopeMentionLoadMode(
  opts: WebScopeMentionLoadOptions,
): Promise<WebScopeLoadMode> {
  if (!opts.isStrictNow()) return 'legacy';
  if (opts.needsMemberships) {
    try {
      await opts.ensureMemberships();
    } catch {
      // Fail closed below if validation still fails.
    }
  }
  if (!opts.isStrictNow()) return 'legacy';
  const status = opts.catalogStatus();
  if (status === 'idle' || status === 'loading') {
    await opts.ensureCatalogLoaded();
    // Capability may flip to false while the catalog request is in flight.
    if (!opts.isStrictNow()) return 'legacy';
  }
  if (!opts.scopeValid()) return 'stop';
  if (opts.catalogStatus() !== 'ready') return 'stop';
  return 'strict';
}

export interface PrepareWebScopeActionOptions {
  embeddedMode?: boolean;
  agentId?: string | null;
  sharedAgentSourceTenantId?: string | number | null;
  agentConfig?: AgentConfigScopeShape | null;
  explicitScope?: KnowledgeScope | null;
  storeScope?: KnowledgeScope | null;
  storeInvalidReason?: string | null;
  storeScopeExplicit?: boolean;
  scopedRetrievalEnabled?: () => boolean;
  rawMemberships: () => Array<{ tenant_id: number; tenant_name?: string; role: string }> | null | undefined;
  ensureAuthMe?: () => Promise<unknown>;
  currentTenantId: number | null | undefined;
  catalogStatus: () => 'idle' | 'loading' | 'ready' | 'error';
  catalogWorkspaces: () => KnowledgeScopeCatalogWorkspace[];
  catalogErrorMessage?: () => string;
  ensureCatalogLoaded: () => Promise<unknown>;
}

export type PrepareWebScopeActionResult =
  | {
      ok: true;
      excluded: true;
      scope: undefined;
      allowedKbIds: null;
      workspaces: KnowledgeScopeCatalogWorkspace[];
      memberships: ActiveWorkspaceMembership[];
    }
  | {
      ok: true;
      excluded: false;
      scope: KnowledgeScope;
      allowedKbIds: Set<string>;
      workspaces: KnowledgeScopeCatalogWorkspace[];
      memberships: ActiveWorkspaceMembership[];
    }
  | {
      ok: false;
      errorType: 'validation' | 'catalog';
      errorCode?: KnowledgeScopeValidationErrorCode | string;
      messageKey: string;
      errorMessage?: string;
    };

export interface ForkLandingKnowledgeScopeState {
  knowledgeScope: KnowledgeScope | null;
  knowledgeScopeExplicit: boolean;
}

export interface ForkLandingSnapshotOptions {
  embeddedMode?: boolean;
  agentId?: string | null;
  sharedAgentSourceTenantId?: string | number | null;
  /** Real persisted request scope from session.last_request_state, if any. */
  persistedScope?: KnowledgeScope | null;
  storeScope?: KnowledgeScope | null;
  persistScopeExplicit: boolean;
  storeScopeExplicit?: boolean;
  storeInvalidReason?: string | null;
  memberships?: Array<{ tenant_id: number; tenant_name?: string; role: string }> | null;
  currentTenantId?: number | null;
}

/**
 * Captures the fork/rewind scope snapshot and whether the scope is an actual
 * explicit choice (user-selected or persisted request scope) rather than a
 * synthesized legacy current-workspace fallback. The snapshot itself is the
 * resolved scope so an explicit scope is never dropped or widened.
 */
export function snapshotWebKnowledgeScopeForNavigation(
  opts: ForkLandingSnapshotOptions,
): ForkLandingKnowledgeScopeState {
  const persistedScope = opts.persistedScope ?? null;
  const explicit = Boolean(
    persistedScope !== null ||
    opts.persistScopeExplicit ||
    opts.storeScopeExplicit ||
    opts.storeInvalidReason,
  );
  if (isLockedLegacyWebContext(opts.embeddedMode, opts.agentId)) {
    return { knowledgeScope: null, knowledgeScopeExplicit: false };
  }
  const res = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: opts.embeddedMode,
    agentId: opts.agentId,
    sharedAgentSourceTenantId: opts.sharedAgentSourceTenantId,
    explicitScope: persistedScope ?? undefined,
    storeScope: opts.storeScope,
    memberships: normalizeActiveMemberships(opts.memberships),
    currentTenantId: opts.currentTenantId,
  });
  const resolved = res.valid && res.scope
    ? cloneKnowledgeScope(res.scope) ?? null
    : null;
  // A real persisted scope is never replaced by a synthesized store fallback.
  const snapshot = resolved
    ?? cloneKnowledgeScope(persistedScope) ?? null
    ?? cloneKnowledgeScope(opts.storeScope) ?? null;
  return {
    knowledgeScope: snapshot,
    knowledgeScopeExplicit: explicit,
  };
}

/**
 * Restores a fork/rewind snapshot without promoting a legacy synthesized
 * scope into an explicit user selection. Explicit scopes stay explicit.
 */
export function restoreWebKnowledgeScopeForNavigation(
  state: ForkLandingKnowledgeScopeState | null | undefined,
  actions: {
    setExplicitKnowledgeScope: (scope: KnowledgeScope) => void;
    restoreLegacyKnowledgeScope?: (scope: KnowledgeScope) => void;
  },
): boolean {
  if (!state?.knowledgeScope) return false;
  if (state.knowledgeScopeExplicit) {
    actions.setExplicitKnowledgeScope(state.knowledgeScope);
    return true;
  }
  if (!actions.restoreLegacyKnowledgeScope) {
    // Never promote a legacy snapshot to explicit just to make restoration work.
    return false;
  }
  actions.restoreLegacyKnowledgeScope(state.knowledgeScope);
  return true;
}

/**
 * Shared fail-closed gate for Web chat send, steer, steer-retry, creatChat, fork, and rewind.
 * Excluded legacy contexts are detected first; scoped-retrieval capability is
 * read live after any catalog await, then memberships and shared-agent source
 * tenant are validated before catalog metadata is expanded.
 */
export async function prepareWebKnowledgeScopeForAction(
  opts: PrepareWebScopeActionOptions,
): Promise<PrepareWebScopeActionResult> {
  const initialResolution = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: opts.embeddedMode,
    agentId: opts.agentId,
    sharedAgentSourceTenantId: opts.sharedAgentSourceTenantId,
    explicitScope: opts.explicitScope,
    storeScope: opts.storeScope,
    memberships: normalizeActiveMemberships(opts.rawMemberships()),
    currentTenantId: opts.currentTenantId,
  });

  if (initialResolution.excluded) {
    return {
      ok: true,
      excluded: true,
      scope: undefined,
      allowedKbIds: null,
      workspaces: [],
      memberships: [],
    };
  }

  if (opts.scopedRetrievalEnabled) {
    if (opts.catalogStatus() === 'idle' || opts.catalogStatus() === 'loading') {
      await opts.ensureCatalogLoaded();
    }
    if (opts.catalogStatus() !== 'ready') {
      return { ok: false, errorType: 'catalog', messageKey: 'knowledgeScope.errors.sendBlockedCatalog' };
    }
    // An untouched new/legacy session retains server-authorized legacy agent and
    // current-workspace behavior. Explicit scopes must never be dropped or widened.
    if (!opts.scopedRetrievalEnabled()) {
      if (opts.explicitScope != null || opts.storeScopeExplicit || opts.storeInvalidReason) {
        return { ok: false, errorType: 'catalog', messageKey: 'knowledgeScope.errors.sendBlockedCatalog' };
      }
      return {
        ok: true, excluded: true, scope: undefined, allowedKbIds: null,
        workspaces: [], memberships: [],
      };
    }
  }

  let memberships = normalizeActiveMemberships(opts.rawMemberships());
  if (memberships.length === 0 && opts.ensureAuthMe) {
    try {
      await opts.ensureAuthMe();
    } catch {
      // Fail closed below if memberships remain empty.
    }
    memberships = normalizeActiveMemberships(opts.rawMemberships());
  }

  const useStoreInvalid =
    (opts.explicitScope === undefined || opts.explicitScope === null) &&
    Boolean(opts.storeInvalidReason);
  if (useStoreInvalid) {
    const code = opts.storeInvalidReason as KnowledgeScopeValidationErrorCode;
    return {
      ok: false,
      errorType: 'validation',
      errorCode: code,
      messageKey: knowledgeScopeValidationMessageKey(code),
    };
  }

  const resolution = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: opts.embeddedMode,
    agentId: opts.agentId,
    sharedAgentSourceTenantId: opts.sharedAgentSourceTenantId,
    explicitScope: opts.explicitScope,
    storeScope: opts.storeScope,
    memberships,
    currentTenantId: opts.currentTenantId,
  });
  if (!resolution.valid || !resolution.scope) {
    return {
      ok: false,
      errorType: 'validation',
      errorCode: resolution.errorCode,
      messageKey: knowledgeScopeValidationMessageKey(resolution.errorCode),
    };
  }

  const statusNow = opts.catalogStatus();
  if (statusNow === 'idle' || statusNow === 'loading') {
    await opts.ensureCatalogLoaded();
  }
  if (opts.catalogStatus() !== 'ready') {
    return {
      ok: false,
      errorType: 'catalog',
      messageKey: 'knowledgeScope.errors.sendBlockedCatalog',
      errorMessage: opts.catalogErrorMessage?.() || undefined,
    };
  }

  const hasSharedSource =
    opts.sharedAgentSourceTenantId !== undefined &&
    opts.sharedAgentSourceTenantId !== null &&
    String(opts.sharedAgentSourceTenantId).trim() !== '';
  const agentBoundary =
    opts.agentConfig || hasSharedSource
      ? buildAgentScopeBoundary(opts.agentConfig, hasSharedSource)
      : null;

  const workspaces = resolveCatalogWorkspacesForScope(
    opts.catalogWorkspaces(),
    memberships,
    opts.currentTenantId,
    resolution.scope,
    agentBoundary,
  );
  const allowedKbIds = new Set(
    workspaces.flatMap((ws) => ws.knowledge_bases.map((kb) => kb.id)),
  );
  const kbFilterCheck = validateScopeKbFilterAgainstCatalog(resolution.scope, allowedKbIds);
  if (!kbFilterCheck.valid) {
    return {
      ok: false,
      errorType: 'validation',
      errorCode: kbFilterCheck.errorCode,
      messageKey: knowledgeScopeValidationMessageKey(kbFilterCheck.errorCode),
    };
  }

  return {
    ok: true,
    excluded: false,
    scope: cloneKnowledgeScope(resolution.scope)!,
    allowedKbIds,
    workspaces,
    memberships,
  };
}
