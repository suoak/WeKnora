export interface KnowledgeSubmitterItem {
  submitter?: { kind?: string; name?: string }
  metadata?: { submitter?: { name?: string } }
  ingestion?: {
    method?: string; trigger?: string; datasource_id?: string; datasource_name?: string
    initiator?: { kind?: string; name?: string }; owner?: { name?: string }
    authorized_user?: { name?: string }; sync_log_id?: string; task_id?: string; synced_at?: string
    historical_owner?: { name?: string; kind?: string }
    historical_attribution?: {
      role?: string; basis?: string; inferred?: boolean; batch_id?: string
      origin_knowledge_base_id?: string; recorded_at?: string; source_audit_ids?: number[]
    }
    api_key_id?: number; api_key_name?: string
  }
}

export function knowledgeSubmitterName(item: KnowledgeSubmitterItem, _systemSyncLabel: string): string {
  if (item.submitter?.kind === 'user' && typeof item.submitter.name === 'string'
    && item.submitter.name.trim()) return item.submitter.name.trim()
  // Historical metadata is evidence for the server to validate, not a display fallback.
  return ''
}

/** Uses only the server's authorized projection; metadata is never an identity. */
export function knowledgePersonSummary(item: KnowledgeSubmitterItem = {}) {
  const ingestion = item.ingestion
  const sync = ingestion?.trigger === 'schedule' ? 'auto'
    : ingestion?.method === 'datasource_sync' && ingestion.trigger === 'manual' ? 'manual' : undefined
  const initiator = ingestion?.initiator
  const actualName = initiator?.kind === 'user' && ingestion?.method === 'datasource_sync'
    && ingestion.trigger === 'manual' ? initiator.name?.trim() : ''
  const submitter = actualName || knowledgeSubmitterName(item, '')
    || (initiator?.kind === 'user' && ['manual', 'api'].includes(ingestion?.trigger || '') ? initiator.name?.trim() : '')
  if (submitter) return { name: submitter, role: 'submitter', sync } as const
  // Authorization and responsibility do not prove who triggered an execution.
  const authorized = ingestion?.authorized_user?.name?.trim()
  if (authorized) return { name: authorized, role: 'authorizer', sync } as const
  const owner = ingestion?.owner?.name?.trim() || ingestion?.historical_owner?.name?.trim()
  if (owner) return { name: owner, role: 'owner', sync } as const
  return { name: '', role: 'submitter', sync } as const
}
