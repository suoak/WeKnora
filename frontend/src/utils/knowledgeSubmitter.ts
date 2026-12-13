export interface KnowledgeSubmitterItem {
  submitter?: { kind?: string; name?: string }
  metadata?: { submitter?: { name?: string } }
  ingestion?: {
    method?: string; trigger?: string; datasource_id?: string; datasource_name?: string
    initiator?: { kind?: string; name?: string }; owner?: { name?: string }
    authorized_user?: { name?: string }; sync_log_id?: string; task_id?: string; synced_at?: string
    api_key_id?: number; api_key_name?: string
  }
}

export function knowledgeSubmitterName(item: KnowledgeSubmitterItem, _systemSyncLabel: string): string {
  if (item.submitter?.kind === 'user' && typeof item.submitter.name === 'string'
    && item.submitter.name.trim()) return item.submitter.name.trim()
  // Historical metadata is evidence for the server to validate, not a display fallback.
  return ''
}
