export type KnowledgeScopeMode =
  | 'all_accessible_workspaces'
  | 'current_workspace'
  | 'selected';

export const MAX_KNOWLEDGE_SCOPE_TENANTS = 128;
export const MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES = 256;
export const BUILTIN_WIKI_FIXER_ID = 'builtin-wiki-fixer';
const MAX_KNOWLEDGE_SCOPE_ID_LENGTH = 128;

export interface KnowledgeScope {
  mode: KnowledgeScopeMode;
  tenant_ids?: number[];
  knowledge_base_ids?: string[];
}

export interface KnowledgeScopeCatalogCapabilities {
  vector?: boolean;
  keyword?: boolean;
  wiki?: boolean;
  graph?: boolean;
  faq?: boolean;
}

export interface KnowledgeScopeCatalogIndexingStrategy {
  vector_enabled?: boolean;
  keyword_enabled?: boolean;
  wiki_enabled?: boolean;
  graph_enabled?: boolean;
}

export interface KnowledgeScopeCatalogKB {
  id: string;
  name: string;
  type: string;
  tenant_id: number;
  capabilities?: KnowledgeScopeCatalogCapabilities;
  indexing_strategy?: KnowledgeScopeCatalogIndexingStrategy;
}

export interface KnowledgeScopeCatalogWorkspace {
  tenant_id: number;
  tenant_name: string;
  knowledge_bases: KnowledgeScopeCatalogKB[];
}

export interface KnowledgeScopeCatalogResponse {
  scoped_retrieval_enabled: boolean;
  workspaces: KnowledgeScopeCatalogWorkspace[];
}

export interface ActiveWorkspaceMembership {
  tenant_id: number;
  tenant_name: string;
  role: string;
}

export type KnowledgeScopeValidationErrorCode =
  | 'invalid_mode'
  | 'selected_empty'
  | 'unexpected_tenant_ids'
  | 'invalid_tenant_id'
  | 'invalid_kb_id'
  | 'too_many_tenants'
  | 'too_many_kbs'
  | 'no_active_memberships'
  | 'current_workspace_not_member'
  | 'unauthorized_workspace'
  | 'shared_agent_unauthorized_workspace'
  | 'shared_agent_scope_mismatch'
  | 'unauthorized_kb';

export interface KnowledgeScopeValidationResult {
  valid: boolean;
  normalized?: KnowledgeScope;
  errorCode?: KnowledgeScopeValidationErrorCode;
}

export function isValidKnowledgeScopeMode(mode: unknown): mode is KnowledgeScopeMode {
  return (
    mode === 'all_accessible_workspaces' ||
    mode === 'current_workspace' ||
    mode === 'selected'
  );
}

export function createDefaultWebKnowledgeScope(): KnowledgeScope {
  return { mode: 'all_accessible_workspaces' };
}

export function cloneKnowledgeScope(
  scope: KnowledgeScope | null | undefined,
): KnowledgeScope | undefined {
  if (!scope) return undefined;
  return {
    mode: scope.mode,
    ...(Array.isArray(scope.tenant_ids) ? { tenant_ids: [...scope.tenant_ids] } : {}),
    ...(Array.isArray(scope.knowledge_base_ids)
      ? { knowledge_base_ids: [...scope.knowledge_base_ids] }
      : {}),
  };
}

function isValidKnowledgeBaseIdentifier(id: unknown): id is string {
  if (typeof id !== 'string') return false;
  if (id.length === 0 || id.length > MAX_KNOWLEDGE_SCOPE_ID_LENGTH) return false;
  if (id.trim() !== id) return false;
  for (let i = 0; i < id.length; i++) {
    const code = id.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return false;
  }
  return true;
}

/**
 * Validates and normalizes a KnowledgeScope matching backend internal/types/knowledge_scope.go.
 * Null/undefined represents explicit legacy single-workspace requests (never coerced to all).
 */
export function validateKnowledgeScope(
  scope: KnowledgeScope | null | undefined,
): KnowledgeScopeValidationResult {
  if (scope == null) {
    return { valid: true, normalized: undefined };
  }
  if (!isValidKnowledgeScopeMode(scope.mode)) {
    return { valid: false, errorCode: 'invalid_mode' };
  }

  const rawTenants = scope.tenant_ids;
  if (rawTenants !== undefined) {
    if (!Array.isArray(rawTenants)) {
      return { valid: false, errorCode: 'invalid_tenant_id' };
    }
    if (rawTenants.length > MAX_KNOWLEDGE_SCOPE_TENANTS) {
      return { valid: false, errorCode: 'too_many_tenants' };
    }
  }

  const rawKBs = scope.knowledge_base_ids;
  if (rawKBs !== undefined) {
    if (!Array.isArray(rawKBs)) {
      return { valid: false, errorCode: 'invalid_kb_id' };
    }
    if (rawKBs.length > MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES) {
      return { valid: false, errorCode: 'too_many_kbs' };
    }
  }

  if (scope.mode === 'selected') {
    if (!rawTenants || rawTenants.length === 0) {
      return { valid: false, errorCode: 'selected_empty' };
    }
  } else if (rawTenants && rawTenants.length > 0) {
    return { valid: false, errorCode: 'unexpected_tenant_ids' };
  }

  const tenants: number[] = [];
  if (rawTenants && rawTenants.length > 0) {
    const seen = new Set<number>();
    for (const id of rawTenants) {
      if (typeof id !== 'number' || !Number.isSafeInteger(id) || id <= 0) {
        return { valid: false, errorCode: 'invalid_tenant_id' };
      }
      if (!seen.has(id)) {
        seen.add(id);
        tenants.push(id);
      }
    }
  }

  const kbs: string[] = [];
  if (rawKBs && rawKBs.length > 0) {
    const seen = new Set<string>();
    for (const id of rawKBs) {
      if (!isValidKnowledgeBaseIdentifier(id)) {
        return { valid: false, errorCode: 'invalid_kb_id' };
      }
      if (!seen.has(id)) {
        seen.add(id);
        kbs.push(id);
      }
    }
  }

  const normalized: KnowledgeScope = {
    mode: scope.mode,
    ...(tenants.length > 0 ? { tenant_ids: tenants } : {}),
    ...(kbs.length > 0 ? { knowledge_base_ids: kbs } : {}),
  };
  return { valid: true, normalized };
}

/**
 * Extracts active workspace memberships returned by /auth/login or /auth/me.
 * Never synthesizes non-member workspaces or uses can_access_all_tenants bypasses.
 */
export function normalizeActiveMemberships(
  memberships: Array<{ tenant_id: number; tenant_name?: string; role: string }> | null | undefined,
): ActiveWorkspaceMembership[] {
  if (!Array.isArray(memberships)) return [];
  const seen = new Set<number>();
  const out: ActiveWorkspaceMembership[] = [];
  for (const m of memberships) {
    if (!m) continue;
    const tid = Number(m.tenant_id);
    if (!Number.isSafeInteger(tid) || tid <= 0 || seen.has(tid)) continue;
    const role = typeof m.role === 'string' ? m.role.trim() : '';
    if (!role) continue;
    seen.add(tid);
    out.push({
      tenant_id: tid,
      tenant_name: typeof m.tenant_name === 'string' && m.tenant_name.trim() ? m.tenant_name.trim() : `#${tid}`,
      role,
    });
  }
  return out;
}

/**
 * Validates both structural scope rules and active workspace membership facts.
 * Stale/non-member tenant IDs fail closed instead of silently dropping to remaining workspaces.
 */
export function validateKnowledgeScopeAgainstMemberships(
  scope: KnowledgeScope | null | undefined,
  memberships: ActiveWorkspaceMembership[],
  currentTenantId: number | null | undefined,
): KnowledgeScopeValidationResult {
  const structural = validateKnowledgeScope(scope);
  if (!structural.valid || !structural.normalized) {
    return structural;
  }
  if (!Array.isArray(memberships) || memberships.length === 0) {
    return { valid: false, errorCode: 'no_active_memberships' };
  }
  const memberIds = new Set(memberships.map((m) => m.tenant_id));
  const normalized = structural.normalized;

  if (normalized.mode === 'current_workspace') {
    const currentId = Number(currentTenantId);
    if (!Number.isSafeInteger(currentId) || currentId <= 0 || !memberIds.has(currentId)) {
      return { valid: false, errorCode: 'current_workspace_not_member' };
    }
  } else if (normalized.mode === 'selected') {
    const requested = normalized.tenant_ids || [];
    for (const id of requested) {
      if (!memberIds.has(id)) {
        return { valid: false, errorCode: 'unauthorized_workspace' };
      }
    }
  }

  return { valid: true, normalized };
}

/**
 * Returns the workspace IDs targeted by scope within the user's active memberships.
 * Fails closed (returns []) if memberships are empty or any targeted workspace is stale/non-member.
 */
export function resolveTargetTenantIdsForScope(
  scope: KnowledgeScope,
  memberships: ActiveWorkspaceMembership[],
  currentTenantId: number | null | undefined,
): number[] {
  const check = validateKnowledgeScopeAgainstMemberships(scope, memberships, currentTenantId);
  if (!check.valid || !check.normalized) {
    return [];
  }
  const normalized = check.normalized;
  switch (normalized.mode) {
    case 'current_workspace': {
      const currentId = Number(currentTenantId);
      return [currentId];
    }
    case 'selected':
      return [...(normalized.tenant_ids || [])];
    case 'all_accessible_workspaces':
      return memberships.map((m) => m.tenant_id);
    default:
      return [];
  }
}

/**
 * Parses a positive safe integer tenant ID. Rejects zero, negative, fractional, or non-numeric strings.
 */
export function parsePositiveTenantId(value: unknown): number | null {
  if (typeof value === 'number') {
    return Number.isSafeInteger(value) && value > 0 ? value : null;
  }
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (!/^[1-9]\d*$/.test(trimmed)) return null;
    const parsed = Number(trimmed);
    return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
  }
  return null;
}

/**
 * Only public/hosted Embed and the locked embedded Wiki fixer retain nil/omitted scope.
 * Normal authenticated Web shared agents must always submit an explicit server-validated KnowledgeScope.
 */
export function isLockedLegacyWebContext(
  embeddedMode?: boolean,
  agentId?: string | null,
): boolean {
  return Boolean(embeddedMode) || agentId === BUILTIN_WIKI_FIXER_ID;
}

export interface AgentScopeBoundary {
  kbSelectionMode?: string | null;
  knowledgeBases?: string[] | null;
  isKbCompatible?: ((kb: KnowledgeScopeCatalogKB) => boolean) | null;
}

export interface ResolveWebScopeOptions {
  embeddedMode?: boolean;
  agentId?: string | null;
  sharedAgentSourceTenantId?: string | number | null;
  explicitScope?: KnowledgeScope | null;
  storeScope?: KnowledgeScope | null;
  memberships: ActiveWorkspaceMembership[];
  currentTenantId: number | null | undefined;
}

export interface ResolveWebScopeResult {
  excluded: boolean;
  valid: boolean;
  scope?: KnowledgeScope;
  errorCode?: KnowledgeScopeValidationErrorCode;
}

/**
 * Resolves the authoritative KnowledgeScope to attach to a Web QA / steer / fork / retry request.
 * Returns { excluded: true, valid: true, scope: undefined } ONLY for Embed or locked Wiki fixer.
 * For normal Web shared agents, binds to the shared agent's verified active member workspace
 * and rejects unauthorized source workspaces or stale/out-of-scope tenant IDs before send.
 */
export function resolveWebKnowledgeScopeForSubmission(
  opts: ResolveWebScopeOptions,
): ResolveWebScopeResult {
  if (isLockedLegacyWebContext(opts.embeddedMode, opts.agentId)) {
    return { excluded: true, valid: true, scope: undefined };
  }

  const rawSource = opts.sharedAgentSourceTenantId;
  const hasSharedSource =
    rawSource !== undefined &&
    rawSource !== null &&
    String(rawSource).trim() !== '';

  if (hasSharedSource) {
    const sourceTid = parsePositiveTenantId(rawSource);
    if (!sourceTid) {
      return { excluded: false, valid: false, errorCode: 'invalid_tenant_id' };
    }
    if (!Array.isArray(opts.memberships) || opts.memberships.length === 0) {
      return { excluded: false, valid: false, errorCode: 'no_active_memberships' };
    }
    const memberIds = new Set(opts.memberships.map((m) => m.tenant_id));
    if (!memberIds.has(sourceTid)) {
      return {
        excluded: false,
        valid: false,
        errorCode: 'shared_agent_unauthorized_workspace',
      };
    }

    const candidate = opts.explicitScope !== undefined ? opts.explicitScope : opts.storeScope;
    if (candidate !== undefined && candidate !== null) {
      const check = validateKnowledgeScopeAgainstMemberships(
        candidate,
        opts.memberships,
        opts.currentTenantId,
      );
      if (!check.valid || !check.normalized) {
        return { excluded: false, valid: false, errorCode: check.errorCode };
      }
      if (check.normalized.mode === 'selected') {
        const tids = check.normalized.tenant_ids || [];
        if (tids.length === 0 || tids.some((id) => id !== sourceTid)) {
          return {
            excluded: false,
            valid: false,
            errorCode: 'shared_agent_scope_mismatch',
          };
        }
      } else if (
        opts.explicitScope !== undefined &&
        opts.explicitScope !== null &&
        check.normalized.mode === 'current_workspace' &&
        Number(opts.currentTenantId) !== sourceTid
      ) {
        return {
          excluded: false,
          valid: false,
          errorCode: 'shared_agent_scope_mismatch',
        };
      }
      const kbs = check.normalized.knowledge_base_ids?.length
        ? [...check.normalized.knowledge_base_ids]
        : undefined;
      return {
        excluded: false,
        valid: true,
        scope: {
          mode: 'selected',
          tenant_ids: [sourceTid],
          ...(kbs ? { knowledge_base_ids: kbs } : {}),
        },
      };
    }

    return {
      excluded: false,
      valid: true,
      scope: {
        mode: 'selected',
        tenant_ids: [sourceTid],
      },
    };
  }

  const candidate =
    opts.explicitScope !== undefined && opts.explicitScope !== null
      ? opts.explicitScope
      : (opts.storeScope ?? createDefaultWebKnowledgeScope());
  const check = validateKnowledgeScopeAgainstMemberships(
    candidate,
    opts.memberships,
    opts.currentTenantId,
  );
  if (!check.valid || !check.normalized) {
    return { excluded: false, valid: false, errorCode: check.errorCode };
  }
  return { excluded: false, valid: true, scope: check.normalized };
}

/**
 * Intersects catalog knowledge bases with an agent's original KB/source boundary.
 */
export function intersectCatalogKBsWithAgentBoundary(
  kbs: KnowledgeScopeCatalogKB[],
  agentBoundary?: AgentScopeBoundary | null,
): KnowledgeScopeCatalogKB[] {
  if (!Array.isArray(kbs) || kbs.length === 0) return [];
  if (!agentBoundary) return [...kbs];

  const mode = agentBoundary.kbSelectionMode;
  if (mode === 'none') {
    return [];
  }
  if (mode === 'selected') {
    const allowed = new Set((agentBoundary.knowledgeBases || []).filter(Boolean));
    return kbs.filter(
      (kb) => allowed.has(kb.id) && (!agentBoundary.isKbCompatible || agentBoundary.isKbCompatible(kb)),
    );
  }
  if (agentBoundary.isKbCompatible) {
    return kbs.filter((kb) => agentBoundary.isKbCompatible!(kb));
  }
  return [...kbs];
}

/**
 * Rejects any optional knowledge_base_ids filter entry outside the catalog/agent-intersected allow-set.
 */
export function validateScopeKbFilterAgainstCatalog(
  scope: KnowledgeScope | null | undefined,
  allowedKbIds: Set<string>,
): KnowledgeScopeValidationResult {
  if (!scope) return { valid: true, normalized: undefined };
  if (scope.knowledge_base_ids && scope.knowledge_base_ids.length > 0) {
    for (const id of scope.knowledge_base_ids) {
      if (!allowedKbIds.has(id)) {
        return { valid: false, errorCode: 'unauthorized_kb' };
      }
    }
  }
  return { valid: true, normalized: scope };
}

/**
 * Resolves visible workspaces and KBs from the authenticated session catalog,
 * intersected with active memberships, the active KnowledgeScope, and optional agent boundary.
 */
export function resolveCatalogWorkspacesForScope(
  catalogWorkspaces: KnowledgeScopeCatalogWorkspace[],
  memberships: ActiveWorkspaceMembership[],
  currentTenantId: number | null | undefined,
  scope: KnowledgeScope,
  agentBoundary?: AgentScopeBoundary | null,
): KnowledgeScopeCatalogWorkspace[] {
  const targetTenants = new Set(resolveTargetTenantIdsForScope(scope, memberships, currentTenantId));
  if (targetTenants.size === 0) return [];
  const kbFilter = scope.knowledge_base_ids?.length ? new Set(scope.knowledge_base_ids) : null;

  const out: KnowledgeScopeCatalogWorkspace[] = [];
  for (const ws of catalogWorkspaces) {
    if (!targetTenants.has(ws.tenant_id)) continue;
    let filteredKbs = kbFilter
      ? ws.knowledge_bases.filter((kb) => kbFilter.has(kb.id))
      : [...ws.knowledge_bases];
    if (agentBoundary) {
      filteredKbs = intersectCatalogKBsWithAgentBoundary(filteredKbs, agentBoundary);
    }
    out.push({
      tenant_id: ws.tenant_id,
      tenant_name: ws.tenant_name,
      knowledge_bases: filteredKbs,
    });
  }
  return out;
}

export function intersectKnowledgeBaseSelection(
  selectedKbIds: string[],
  allowedKbIds: Set<string>,
): string[] {
  if (!Array.isArray(selectedKbIds) || selectedKbIds.length === 0 || allowedKbIds.size === 0) {
    return [];
  }
  return selectedKbIds.filter((id) => allowedKbIds.has(id));
}

export function intersectTagSelection<T extends { id: string; kbId: string }>(
  selectedTags: T[],
  allowedKbIds: Set<string>,
): T[] {
  if (!Array.isArray(selectedTags) || selectedTags.length === 0 || allowedKbIds.size === 0) {
    return [];
  }
  return selectedTags.filter((tag) => tag && tag.kbId && allowedKbIds.has(tag.kbId));
}

export function intersectFileSelection(
  selectedFileIds: string[],
  fileKbMap: Record<string, string> | undefined,
  allowedKbIds: Set<string>,
): string[] {
  if (!Array.isArray(selectedFileIds) || selectedFileIds.length === 0 || allowedKbIds.size === 0) {
    return [];
  }
  return selectedFileIds.filter((id) => {
    const kbId = fileKbMap?.[id];
    return typeof kbId === 'string' && allowedKbIds.has(kbId);
  });
}

export function knowledgeScopeValidationMessageKey(code?: KnowledgeScopeValidationErrorCode): string {
  switch (code) {
    case 'selected_empty':
      return 'knowledgeScope.errors.selectedEmpty';
    case 'too_many_tenants':
      return 'knowledgeScope.errors.tooManyWorkspaces';
    case 'too_many_kbs':
      return 'knowledgeScope.errors.tooManyKbs';
    case 'no_active_memberships':
      return 'knowledgeScope.errors.noActiveMemberships';
    case 'current_workspace_not_member':
      return 'knowledgeScope.errors.currentNotMember';
    case 'unauthorized_workspace':
      return 'knowledgeScope.errors.staleSelectedWorkspaces';
    case 'shared_agent_unauthorized_workspace':
      return 'knowledgeScope.errors.sharedAgentUnauthorizedWorkspace';
    case 'shared_agent_scope_mismatch':
      return 'knowledgeScope.errors.sharedAgentScopeMismatch';
    case 'unauthorized_kb':
      return 'knowledgeScope.errors.unauthorizedKb';
    default:
      return 'knowledgeScope.errors.invalidScope';
  }
}
