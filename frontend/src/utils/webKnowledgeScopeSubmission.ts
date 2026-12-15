import {
  cloneKnowledgeScope,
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

/**
 * Shared fail-closed gate for Web chat send, steer, steer-retry, creatChat, fork, and rewind.
 * Validates caller memberships and shared-agent source tenant BEFORE querying catalog or expanding metadata.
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
