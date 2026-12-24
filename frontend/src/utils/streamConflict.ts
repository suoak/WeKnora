/**
 * Safe classification of HTTP 409 responses from the chat stream client.
 *
 * Only the two real producers proven in the backend are classified:
 * - POST chat endpoint: the session already has an active turn (error code
 *   1005 with the fixed conflict message).
 * - GET continue-stream: scoped source evidence is still pending (the fixed
 *   safe retry reason emitted by scopedStreamHTTPError).
 *
 * Every other 409 (including unknown bodies, HTML pages, other endpoints or
 * other methods) stays generic and must not be guessed into either branch.
 */
export type StreamConflictKind = 'active_turn' | 'scoped_evidence_pending' | 'other'

export interface StreamConflictMeta {
  kind: StreamConflictKind
  status: number
  method: string
  path: string
  code?: number | string
  requestId?: string
}

export const ACTIVE_TURN_CONFLICT_MESSAGE = 'another turn is already running in this session'
export const SCOPED_PENDING_RETRY_REASON = 'Source evidence unavailable; retry the request'

const CHAT_POST_PATH = /\/api\/v1\/(?:embed\/[^/]+\/)?(?:agent-chat|knowledge-chat)\/[^/]+\/?$/
const CONTINUE_STREAM_PATH = /\/api\/v1\/sessions\/continue-stream\/[^/]+\/?$/

export function safeStreamPath(url: string): string {
  try {
    return new URL(url, 'http://local').pathname
  } catch {
    return ''
  }
}

function parseJSONObject(bodyText: string | undefined): Record<string, unknown> | null {
  if (!bodyText) return null
  try {
    const parsed: unknown = JSON.parse(bodyText)
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed)
      ? parsed as Record<string, unknown>
      : null
  } catch {
    return null
  }
}

export function classifyStreamConflict(input: {
  status: number
  method?: string
  url: string
  bodyText?: string
  requestId?: string
}): StreamConflictMeta | null {
  if (input.status !== 409) return null
  const method = (input.method || 'GET').toUpperCase()
  const path = safeStreamPath(input.url)
  const base = { status: input.status, method, path, requestId: input.requestId }
  const parsed = parseJSONObject(input.bodyText)

  if (method === 'GET' && CONTINUE_STREAM_PATH.test(path)) {
    // Match only the exact current producer body:
    // {"error":"Source evidence unavailable; retry the request"}.
    // No extra keys or guessed codes are accepted for pending evidence.
    const keys = parsed ? Object.keys(parsed) : []
    if (keys.length === 1 && keys[0] === 'error' && parsed?.error === SCOPED_PENDING_RETRY_REASON) {
      return { ...base, kind: 'scoped_evidence_pending' }
    }
  }

  if (method === 'POST' && CHAT_POST_PATH.test(path) && parsed) {
    // Match only the proven AppError envelope emitted by the active-turn
    // producers: {"success":false,"error":{"code":1005,"message":"another
    // turn is already running in this session","details":...}}.
    const errorObject = parsed.error && typeof parsed.error === 'object' && !Array.isArray(parsed.error)
      ? parsed.error as Record<string, unknown>
      : null
    if (errorObject?.code === 1005 && errorObject?.message === ACTIVE_TURN_CONFLICT_MESSAGE &&
        parsed.success === false && (parsed.details === undefined || parsed.details === null ||
          typeof parsed.details === 'object')) {
      return { ...base, kind: 'active_turn', code: 1005 }
    }
  }

  return { ...base, kind: 'other' }
}
