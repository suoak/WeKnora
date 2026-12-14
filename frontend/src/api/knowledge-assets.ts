import { get, post } from '@/utils/request'
import { makeSteerClientId as newOperationID } from '@/utils/steerId'

export interface RecycleEntry {
  id: string
  knowledge_id: string
  knowledge_base_id: string
  tenant_id: number
  title: string
  reason: string
  actor_id: string
  trashed_at: string
  state: string
  version: number
  metadata_redacted: boolean
  can_restore: boolean
}

export interface RecyclePage {
  items: RecycleEntry[]
  total: number
  page: number
  page_size: number
}

export function listRecycledKnowledge(query: {
  scope: string; search: string; page: number; page_size: number; knowledge_base_id?: string
}) {
  return get<{ success: boolean; data: RecyclePage }>('/api/v1/knowledge-assets/recycle-bin', { params: query })
}

export function restoreRecycledKnowledge(entries: RecycleEntry[], operationID: string) {
  return post<{ success: boolean; message?: string }>('/api/v1/knowledge-assets/restore', {
    record_ids: entries.map(entry => entry.id),
    expected_versions: Object.fromEntries(entries.map(entry => [entry.id, entry.version])),
    operation_id: operationID,
  })
}

export function trashKnowledge(ids: string[], reason = '', operationID = newOperationID()) {
  return post('/api/v1/knowledge-assets/trash', { ids, reason, operation_id: operationID })
}
