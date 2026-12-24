import type { StreamConflictMeta } from './streamConflict'

export interface StreamConflictNotice {
  kind: 'active_turn' | 'scoped_evidence_pending'
  messageKey: string
  requestId?: string
  sessionId: string
}

/**
 * Immutable identity of the attempt that opened a stream. The handler must
 * not infer this later from mutable state such as lastStreamRequest.
 */
export interface StreamConflictAttempt {
  attemptKey: string
  sessionId: string
}

/**
 * Returns a fixed, non-destructive notice for a classified 409 conflict.
 * The notice is only produced when the response identifies the same active
 * session and the same immutable attempt. Rows, drafts, history, and server
 * state are never mutated here; mismatched/stale responses return null so
 * the caller keeps the generic failure path.
 */
export function handleStreamConflict(input: {
  meta: StreamConflictMeta | null
  activeSessionId: string
  attempt: StreamConflictAttempt | null
}): StreamConflictNotice | null {
  const { meta, activeSessionId, attempt } = input
  if (!meta || !attempt || meta.kind === 'other' || meta.status !== 409 || !meta.path) return null
  if (!meta.attemptKey || meta.attemptKey !== attempt.attemptKey) return null
  if (!meta.sessionId || meta.sessionId !== activeSessionId || attempt.sessionId !== activeSessionId) {
    return null
  }
  if (meta.kind === 'scoped_evidence_pending') {
    if (meta.method !== 'GET') return null
    return {
      kind: 'scoped_evidence_pending',
      messageKey: 'input.messages.scopedEvidencePending',
      requestId: meta.requestId,
      sessionId: meta.sessionId,
    }
  }
  if (meta.kind === 'active_turn') {
    if (meta.method !== 'POST') return null
    return {
      kind: 'active_turn',
      messageKey: 'input.messages.activeTurnRunning',
      requestId: meta.requestId,
      sessionId: meta.sessionId,
    }
  }
  return null
}
