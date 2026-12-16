import { get } from '@/utils/request';
import type {
  KnowledgeScopeCatalogCapabilities,
  KnowledgeScopeCatalogIndexingStrategy,
  KnowledgeScopeCatalogKB,
  KnowledgeScopeCatalogResponse,
  KnowledgeScopeCatalogWorkspace,
} from '@/types/knowledgeScope';

function parseCapabilities(raw: unknown): KnowledgeScopeCatalogCapabilities | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const obj = raw as Record<string, unknown>;
  const out: KnowledgeScopeCatalogCapabilities = {};
  if (typeof obj.vector === 'boolean') out.vector = obj.vector;
  if (typeof obj.keyword === 'boolean') out.keyword = obj.keyword;
  if (typeof obj.wiki === 'boolean') out.wiki = obj.wiki;
  if (typeof obj.graph === 'boolean') out.graph = obj.graph;
  if (typeof obj.faq === 'boolean') out.faq = obj.faq;
  return Object.keys(out).length > 0 ? out : undefined;
}

function parseIndexingStrategy(raw: unknown): KnowledgeScopeCatalogIndexingStrategy | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const obj = raw as Record<string, unknown>;
  const out: KnowledgeScopeCatalogIndexingStrategy = {};
  if (typeof obj.vector_enabled === 'boolean') out.vector_enabled = obj.vector_enabled;
  if (typeof obj.keyword_enabled === 'boolean') out.keyword_enabled = obj.keyword_enabled;
  if (typeof obj.wiki_enabled === 'boolean') out.wiki_enabled = obj.wiki_enabled;
  if (typeof obj.graph_enabled === 'boolean') out.graph_enabled = obj.graph_enabled;
  return Object.keys(out).length > 0 ? out : undefined;
}

export const KNOWLEDGE_SCOPE_CATALOG_PATH = '/api/v1/sessions/knowledge-scope/catalog';

export class KnowledgeScopeCatalogError extends Error {
  readonly code: 'unavailable' | 'invalid';

  constructor(message: string, code: 'unavailable' | 'invalid' = 'unavailable') {
    super(message);
    this.name = 'KnowledgeScopeCatalogError';
    this.code = code;
  }
}

export function parseKnowledgeScopeCatalogResponse(payload: unknown): KnowledgeScopeCatalogResponse {
  if (!payload || typeof payload !== 'object') {
    throw new KnowledgeScopeCatalogError('Invalid knowledge scope catalog payload', 'invalid');
  }
  const raw = payload as Record<string, unknown>;
  if (raw.success === false) {
    throw new KnowledgeScopeCatalogError(
      typeof raw.message === 'string' && raw.message ? raw.message : 'Knowledge scope catalog unavailable',
      'unavailable',
    );
  }
  const body =
    raw.data && typeof raw.data === 'object' && !Array.isArray(raw.data)
      ? (raw.data as Record<string, unknown>)
      : raw;

  if (!Array.isArray(body.workspaces)) {
    throw new KnowledgeScopeCatalogError('Knowledge scope catalog missing workspaces array', 'invalid');
  }

  const seenTenants = new Set<number>();
  const workspaces: KnowledgeScopeCatalogWorkspace[] = [];

  for (const item of body.workspaces) {
    if (!item || typeof item !== 'object') {
      throw new KnowledgeScopeCatalogError('Malformed workspace entry in scope catalog', 'invalid');
    }
    const ws = item as Record<string, unknown>;
    const tenantId = Number(ws.tenant_id);
    if (!Number.isSafeInteger(tenantId) || tenantId <= 0) {
      throw new KnowledgeScopeCatalogError('Invalid tenant_id in scope catalog', 'invalid');
    }
    if (seenTenants.has(tenantId)) {
      throw new KnowledgeScopeCatalogError('Duplicate tenant_id in scope catalog', 'invalid');
    }
    seenTenants.add(tenantId);

    const tenantName =
      typeof ws.tenant_name === 'string' && ws.tenant_name.trim()
        ? ws.tenant_name.trim()
        : `#${tenantId}`;

    if (ws.knowledge_bases !== undefined && ws.knowledge_bases !== null && !Array.isArray(ws.knowledge_bases)) {
      throw new KnowledgeScopeCatalogError('Invalid knowledge_bases in scope catalog', 'invalid');
    }

    const rawKBs = Array.isArray(ws.knowledge_bases) ? ws.knowledge_bases : [];
    const seenKBs = new Set<string>();
    const knowledgeBases: KnowledgeScopeCatalogKB[] = [];

    for (const rawKB of rawKBs) {
      if (!rawKB || typeof rawKB !== 'object') {
        throw new KnowledgeScopeCatalogError('Malformed knowledge base entry in scope catalog', 'invalid');
      }
      const kb = rawKB as Record<string, unknown>;
      const id = typeof kb.id === 'string' ? kb.id.trim() : '';
      const kbTenantId = Number(kb.tenant_id);
      if (!id || !Number.isSafeInteger(kbTenantId) || kbTenantId !== tenantId) {
        throw new KnowledgeScopeCatalogError('Invalid or mismatched knowledge base in scope catalog', 'invalid');
      }
      if (seenKBs.has(id)) continue;
      seenKBs.add(id);
      const capabilities = parseCapabilities(kb.capabilities);
      const indexingStrategy = parseIndexingStrategy(kb.indexing_strategy);
      knowledgeBases.push({
        id,
        name: typeof kb.name === 'string' && kb.name.trim() ? kb.name.trim() : id,
        type: typeof kb.type === 'string' && kb.type.trim() ? kb.type.trim() : 'document',
        tenant_id: tenantId,
        ...(capabilities ? { capabilities } : {}),
        ...(indexingStrategy ? { indexing_strategy: indexingStrategy } : {}),
      });
    }

    workspaces.push({
      tenant_id: tenantId,
      tenant_name: tenantName,
      knowledge_bases: knowledgeBases,
    });
  }

  return { workspaces, scoped_retrieval_enabled: body.scoped_retrieval_enabled === true };
}

/**
 * Fetches authenticated member workspace & KB catalog for optional KnowledgeScope filtering.
 * Uses only the authenticated session catalog endpoint; never falls back to portal/spaces.
 */
export async function getKnowledgeScopeCatalog(): Promise<KnowledgeScopeCatalogResponse> {
  try {
    const response = await get(KNOWLEDGE_SCOPE_CATALOG_PATH);
    return parseKnowledgeScopeCatalogResponse(response);
  } catch (err) {
    if (err instanceof KnowledgeScopeCatalogError) {
      throw err;
    }
    const msg =
      err && typeof err === 'object' && 'message' in err && typeof (err as { message?: unknown }).message === 'string'
        ? (err as { message: string }).message
        : 'Failed to load knowledge scope catalog';
    throw new KnowledgeScopeCatalogError(msg, 'unavailable');
  }
}
