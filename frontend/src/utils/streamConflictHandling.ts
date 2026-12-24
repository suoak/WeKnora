import type { StreamConflictMeta } from './streamConflict'

export interface StreamConflictNotice {
  kind: 'active_turn' | 'scoped_evidence_pending'
  messageKey: string
  requestId?: string
  showRefresh: boolean
}

export interface PendingSendAttempt<Row extends Record<string, unknown> = Record<string, unknown>> {
  row: Row
  sessionId: string
  requestId: string
  content: string
}

export interface ConflictInputField {
  isDraftEmpty?: () => boolean
  prefill?: (text: string) => void
}

/**
 * Applies the UI-side contract for an already classified stream conflict.
 * Returns null when the response is not one of the two handled producers so
 * the caller keeps the original generic stream error path.
 *
 * For active-turn conflicts the optimistic row may only be removed when the
 * conflict belongs to that exact request/session and the composer is empty;
 * in that case the original text is restored into the composer. When the
 * composer already holds newer user input, the row stays visible with a
 * not-sent marker and the newer draft is never overwritten.
 */
export function handleStreamConflict<Row extends Record<string, unknown>>(input: {
  meta: StreamConflictMeta | null
  activeSessionId: string
  pendingAttempt: PendingSendAttempt<Row> | null
  messagesList: Row[]
  inputField?: ConflictInputField | null
}): StreamConflictNotice | null {
  const { meta, activeSessionId, pendingAttempt, messagesList, inputField } = input
  if (!meta) return null
  if (meta.kind === 'scoped_evidence_pending') {
    return {
      kind: 'scoped_evidence_pending',
      messageKey: 'input.messages.scopedEvidencePending',
      refreshLabelKey: 'common.refresh',
      requestId: meta.requestId,
      showRefresh: true,
    }
  }
  if (meta.kind !== 'active_turn') return null

  const pending = pendingAttempt
  if (!pending || !meta.requestId || pending.requestId !== meta.requestId ||
      pending.sessionId !== activeSessionId) {
    return null
  }
  const index = messagesList.indexOf(pending.row)
  if (index < 0) return null

  const hasRichInput = (Array.isArray(pending.row.images) && pending.row.images.length > 0) ||
    (Array.isArray(pending.row.attachments) && pending.row.attachments.length > 0)
  const draftEmpty = Boolean(inputField?.isDraftEmpty?.())
  if (draftEmpty && !hasRichInput) {
    messagesList.splice(index, 1)
    inputField?.prefill?.(pending.content)
  } else {
    // Rich attachments or a newer draft cannot be reconstructed from text
    // alone; keep this exact row visible and mark it not sent.
    pending.row._notSent = true
  }
  return {
    kind: 'active_turn',
    messageKey: 'input.messages.activeTurnRunning',
    requestId: meta.requestId,
    showRefresh: false,
  }
}
