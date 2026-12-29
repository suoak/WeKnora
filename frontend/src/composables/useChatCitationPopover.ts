import type { Ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { getChunkByIdOnly } from '@/api/knowledge-base'
import { getEmbedChunkById } from '@/api/embed'
import { getMessageKnowledgeChunk } from '@/api/chat/knowledgeSources'
import type { CitationKnowledgeRef } from '@/utils/citationMarkdown'
import { useCitationPopover } from './useCitationPopover'

export { clearCitationChunkCache } from '@/utils/citationChunkCache'
export type { CitationFloatState } from './useCitationPopover'

export type ChatCitationPopoverOptions = {
  getKnowledgeReferences?: () => CitationKnowledgeRef[] | null | undefined
  embedChannelId?: () => string | undefined
  embedToken?: () => string | undefined
  sessionId?: () => string | undefined
  messageId?: () => string | undefined
  knowledgeScoped?: () => boolean
  isDisabled?: () => boolean
}

export function useChatCitationPopover(rootRef: Ref<HTMLElement | null>, options?: ChatCitationPopoverOptions) {
  const { t } = useI18n()
  return useCitationPopover(rootRef, {
    mode: 'chat',
    getKnowledgeReferences: options?.getKnowledgeReferences,
    getMessageId: options?.messageId,
    getSessionId: options?.sessionId,
    knowledgeScoped: options?.knowledgeScoped,
    isDisabled: options?.isDisabled,
    getCacheScope: () => {
      const channel = options?.embedChannelId?.()
      const token = options?.embedToken?.()
      if (!channel && options?.knowledgeScoped?.()) {
        return `message-source:${options.sessionId?.() || ''}:${options.messageId?.() || ''}`
      }
      return channel && token ? `embed:${channel}:${token}` : options?.sessionId?.() || 'default'
    },
    fetchChunk: (chunkId) => {
      const channel = options?.embedChannelId?.()
      const token = options?.embedToken?.()
      if (!channel && options?.knowledgeScoped?.()) {
        const refs = options.getKnowledgeReferences?.() as Array<Record<string, any>> | undefined
        const hit = refs?.find((ref) => ref?.id === chunkId || ref?.chunk_ids?.includes(chunkId))
        return getMessageKnowledgeChunk({ sessionId: options.sessionId?.() || '',
          messageId: options.messageId?.() || '', knowledgeId: hit?.knowledge_id || '' }, chunkId)
      }
      return channel && token ? getEmbedChunkById(channel, token, chunkId) : getChunkByIdOnly(chunkId)
    },
    notFoundError: () => t('agentStream.citation.notFound'),
    loadError: () => t('agentStream.citation.loadFailed'),
  })
}
