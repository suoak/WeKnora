import { get, getDown } from '@/utils/request'
import { messageKnowledgeSourcePath, type MessageKnowledgeSource } from '@/utils/messageKnowledgeSource'

export function getMessageKnowledgeSource(source: MessageKnowledgeSource) {
  return get(messageKnowledgeSourcePath(source))
}

export function getMessageKnowledgeChunk(source: MessageKnowledgeSource, chunkId: string) {
  if (!String(chunkId || '').trim()) throw new Error('Missing source chunk')
  return get(`${messageKnowledgeSourcePath(source)}/chunks/${encodeURIComponent(chunkId)}`)
}

export function previewMessageKnowledgeSource(source: MessageKnowledgeSource): Promise<Blob> {
  return getDown(`${messageKnowledgeSourcePath(source)}/preview`)
}

export function downloadMessageKnowledgeSource(source: MessageKnowledgeSource): Promise<Blob> {
  return getDown(`${messageKnowledgeSourcePath(source)}/download`)
}
