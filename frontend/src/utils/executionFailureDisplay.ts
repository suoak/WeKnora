/**
 * Safe presentation mapping for failed-turn execution terminals.
 *
 * The backend persists only whitelisted structured codes. The frontend must
 * never infer authorization or model failures from raw error text, a stop
 * reason, a stage, or the generic `execution_error` code. Unknown, missing,
 * and generic codes fall back to one actionable unknown-error message.
 */
export const EXECUTION_FAILURE_MESSAGE_KEYS: Readonly<Record<string, string>> = {
  coverage_timeout: 'chat.executionCoverageTimeout',
  access_denied: 'chat.executionAccessDenied',
  synthesis_failed: 'chat.executionSynthesisFailed',
  deadline_exceeded: 'chat.executionDeadlineExceeded',
  cancelled: 'chat.executionCancelled',
}

export const EXECUTION_FAILURE_UNKNOWN_KEY = 'chat.executionUnknownError'

/**
 * Returns the exact whitelisted terminal code, or `unknown` for missing,
 * malformed, generic `execution_error`, or unrecognized values.
 */
export function executionFailureDetailCode(terminal: unknown): string {
  const code =
    terminal && typeof terminal === 'object'
      ? (terminal as { code?: unknown }).code
      : undefined
  if (
    typeof code === 'string' &&
    Object.prototype.hasOwnProperty.call(EXECUTION_FAILURE_MESSAGE_KEYS, code)
  ) {
    return code
  }
  return 'unknown'
}

/** Safe localized message key for a failed-turn terminal; never raw text. */
export function executionFailureMessageKey(terminal: unknown): string {
  const code = executionFailureDetailCode(terminal)
  return code === 'unknown' ? EXECUTION_FAILURE_UNKNOWN_KEY : EXECUTION_FAILURE_MESSAGE_KEYS[code]
}
