export type MessageKnowledgeSource = { sessionId: string; messageId: string; knowledgeId: string }

export function messageKnowledgeSourcePath(source: MessageKnowledgeSource): string {
  const values = [source.sessionId, source.messageId, source.knowledgeId]
  if (values.some((value) => !String(value || '').trim() || value === '.' || value === '..')) {
    throw new Error('Missing message source context')
  }
  const [session, message, knowledge] = values.map((value) => encodeURIComponent(String(value)))
  return `/api/v1/sessions/${session}/messages/${message}/knowledge/${knowledge}`
}
