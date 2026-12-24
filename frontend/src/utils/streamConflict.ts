/**
 * Safe classification of HTTP 409 conflict responses from the chat stream
 * client. Only the two proven backend producers are recognized:
 * - POST chat endpoint: active turn conflict (AppError code 1005 with the
 *   fixed message from the live-run guard).
 * - GET continue-stream: scoped source evidence pending (the fixed safe
 *   retry response from scopedStreamHTTPError, with no extra keys).
 *
 * Every other 409 (unknown body, HTML page, other route, or a path that only
 * ends like one of these routes) stays 'other' and uses the generic stream
 * error path. Matching is against the parsed URL pathname, strictly anchored
 * to the registered route shape.
 */
export type StreamConflictKind = 'active_turn' | 'scoped_evidence_pending' | 'other'

export interface StreamConflictMeta {
  kind: StreamConflictKind
  status: number
  method: string
  path: string
  sessionId: string
  code?: number
  requestId?: string
  attemptKey?: string
}

export const ACTIVE_TURN_CONFLICT_MESSAGE = 'another turn is already running in this session'
export const SCOPED_PENDING_RETRY_REASON = 'Source evidence unavailable; retry the request'

const CHAT_POST_PATH = /^\/api\/v1\/(?:embed\/[^/]+\/)?(?:agent-chat|knowledge-chat)\/([^/]+)$/
const CONTINUE_STREAM_PATH = /^\/api\/v1\/sessions\/continue-stream\/([^/]+)$/

export function safeStreamPath(url: string): string {
  if (!/^https?:\/\//i.test(url) && !url.startsWith('/')) return ''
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
  attemptKey?: string
}): StreamConflictMeta | null {
  if (input.status !== 409) return null
  const method = (input.method || 'GET').toUpperCase()
  const path = safeStreamPath(input.url)
  const base = {
    status: input.status, method, path, sessionId: '',
    requestId: input.requestId, attemptKey: input.attemptKey,
  }
  const parsed = parseJSONObject(input.bodyText)

  const continueMatch = CONTINUE_STREAM_PATH.exec(path)
  if (method === 'GET' && continueMatch && parsed) {
    const keys = Object.keys(parsed)
    if (keys.length === 1 && keys[0] === 'error' && parsed.error === SCOPED_PENDING_RETRY_REASON) {
      return { ...base, sessionId: continueMatch[1], kind: 'scoped_evidence_pending' }
    }
  }

  const chatMatch = CHAT_POST_PATH.exec(path)
  if (method === 'POST' && chatMatch && parsed) {
    const topKeys = Object.keys(parsed)
    const errorObject = parsed.error && typeof parsed.error === 'object' && !Array.isArray(parsed.error)
      ? parsed.error as Record<string, unknown>
      : null
    const errorKeys = errorObject ? Object.keys(errorObject) : []
    const isEnvelope = topKeys.length === 2 && topKeys.includes('success') && topKeys.includes('error')
    const hasOnlyErrorFields = errorKeys.every((key) =>
      key === 'code' || key === 'message' || key === 'details')
    if (isEnvelope && hasOnlyErrorFields && errorObject?.code === 1005 &&
        errorObject?.message === ACTIVE_TURN_CONFLICT_MESSAGE &&
        parsed.success === false && (parsed.details === undefined || parsed.details === null ||
          typeof parsed.details === 'object')) {
      return { ...base, sessionId: chatMatch[1], kind: 'active_turn', code: 1005 }
    }
  }

  return { ...base, kind: 'other' }
}
