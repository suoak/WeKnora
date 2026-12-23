import { get, post } from '@/utils/request'

export interface WebDocument {
  knowledge_id: string
  title: string
  tenant_id: number
  workspace: string
  knowledge_base_id: string
  knowledge_base_name: string
  folder_path?: string
  content_updated_at?: string
  content_updated_at_source?: 'content_change' | 'document_added'
  snippet: string
  chunk_id?: string
  match_type: string
  redacted?: boolean
  source_locators?: unknown[]
}
export interface WebDocumentMeta {
  partial: boolean
  truncated: boolean
  has_more: boolean
  reasons: string[]
  warnings?: string[]
}
export function searchWebDocuments(query: string, kbId?: string) {
  return post('/api/v1/knowledge/document-search', {
    query, scope: kbId ? 'current_kb' : 'all', knowledge_base_id: kbId,
    offset: 0, limit: 30,
  })
}
export function previewWebDocument(id: string, chunkId?: string) {
  const suffix = chunkId ? `?chunk_id=${encodeURIComponent(chunkId)}` : ''
  return get(`/api/v1/knowledge/document-search/${encodeURIComponent(id)}/text${suffix}`)
}
