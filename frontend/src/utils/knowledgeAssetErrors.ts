type Translate = (key: string, params?: any) => string

const REASON_KEYS: Record<string, string> = {
  not_personal_home: 'personalReasonNotPersonalHome',
  not_sole_personal_owner: 'personalReasonNotSolePersonalOwner',
  ambiguous_home_ownership: 'personalReasonAmbiguousHomeOwnership',
  not_kb_creator: 'personalReasonNotKBCreator',
  other_private_owner: 'personalReasonOtherPrivateOwner',
  unsupported_kb_type: 'personalReasonUnsupportedKBType',
  organization_workspace: 'personalReasonOrganizationWorkspace',
  shared_kb_or_agent: 'personalReasonSharedKBOrAgent',
  published_or_policy_bound: 'personalReasonPublishedOrPolicyBound',
  managed_or_protected_source: 'personalReasonManagedOrProtectedSource',
  core_protected_or_other_owner: 'personalReasonCoreProtectedOrOtherOwner',
  document_limit_exceeded: 'personalReasonDocumentLimitExceeded',
  deleting_in_progress: 'personalReasonDeletingInProgress',
  lifecycle_conflict: 'personalReasonLifecycleConflict',
  document_not_recoverable: 'personalReasonDocumentNotRecoverable',
  embedding_model_unavailable: 'personalReasonEmbeddingModelUnavailable',
  restore_window_denied: 'personalReasonRestoreWindowDenied',
  restoring_incomplete: 'personalReasonRestoringIncomplete',
  incomplete_manifest: 'personalReasonIncompleteManifest',
  rebuild_required: 'personalReasonRebuildRequired',
  conflict: 'personalReasonConflict',
  protected_container: 'personalReasonProtectedContainer',
  document_batch_restricted: 'personalReasonDocumentBatchRestricted',
  clear_contents_unavailable: 'personalReasonClearContentsUnavailable',
}

/** Extract the stable machine reason from either flattened or nested API errors. */
export function knowledgeAssetErrorReason(error: any): string {
  const candidates = [
    error?.error?.details?.reason,
    error?.details?.reason,
    error?.response?.data?.error?.details?.reason,
    error?.response?.data?.details?.reason,
  ]
  for (const value of candidates) {
    if (typeof value === 'string' && value) return value
  }
  return ''
}

/** Resolve localized friendly text for fixed knowledge-asset reasons. */
export function knowledgeAssetErrorMessage(
  error: any,
  fallback: string,
  t: Translate,
  params?: any,
): string {
  const reason = knowledgeAssetErrorReason(error)
  switch (reason) {
    case 'not_personal_home': return t('assets.personalReasonNotPersonalHome', params)
    case 'not_sole_personal_owner': return t('assets.personalReasonNotSolePersonalOwner', params)
    case 'ambiguous_home_ownership': return t('assets.personalReasonAmbiguousHomeOwnership', params)
    case 'not_kb_creator': return t('assets.personalReasonNotKBCreator', params)
    case 'other_private_owner': return t('assets.personalReasonOtherPrivateOwner', params)
    case 'unsupported_kb_type': return t('assets.personalReasonUnsupportedKBType', params)
    case 'organization_workspace': return t('assets.personalReasonOrganizationWorkspace', params)
    case 'shared_kb_or_agent': return t('assets.personalReasonSharedKBOrAgent', params)
    case 'published_or_policy_bound': return t('assets.personalReasonPublishedOrPolicyBound', params)
    case 'managed_or_protected_source': return t('assets.personalReasonManagedOrProtectedSource', params)
    case 'core_protected_or_other_owner': return t('assets.personalReasonCoreProtectedOrOtherOwner', params)
    case 'document_limit_exceeded': return t('assets.personalReasonDocumentLimitExceeded', params)
    case 'deleting_in_progress': return t('assets.personalReasonDeletingInProgress', params)
    case 'lifecycle_conflict': return t('assets.personalReasonLifecycleConflict', params)
    case 'document_not_recoverable': return t('assets.personalReasonDocumentNotRecoverable', params)
    case 'embedding_model_unavailable': return t('assets.personalReasonEmbeddingModelUnavailable', params)
    case 'restore_window_denied': return t('assets.personalReasonRestoreWindowDenied', params)
    case 'restoring_incomplete': return t('assets.personalReasonRestoringIncomplete', params)
    case 'incomplete_manifest': return t('assets.personalReasonIncompleteManifest', params)
    case 'rebuild_required': return t('assets.personalReasonRebuildRequired', params)
    case 'conflict': return t('assets.personalReasonConflict', params)
    case 'protected_container': return t('assets.personalReasonProtectedContainer', params)
    case 'document_batch_restricted': return t('assets.personalReasonDocumentBatchRestricted', params)
    case 'clear_contents_unavailable': return t('assets.personalReasonClearContentsUnavailable', params)
    default: return error?.message || fallback
  }
}

export function isKnownKnowledgeAssetReason(reason: string): boolean {
  return Object.prototype.hasOwnProperty.call(REASON_KEYS, reason)
}

const PERSONAL_RECOVERY_NOT_APPLICABLE_REASONS = new Set([
  'not_personal_home',
  'not_sole_personal_owner',
])

/**
 * Recognize the backend's "personal container recovery does not apply to this
 * workspace" 403 from `GET /api/v1/knowledge-bases/recovery-bin`.
 *
 * Only the stable applicability reasons are accepted, plus the legacy
 * response emitted before those reasons were attached (`code: 1002` with the
 * exact fixed message and no details). Every other 403 (workspace membership,
 * role or API key denial), 401, 500 and transport error stays a real error so
 * the UI never silently swallows a genuine failure.
 */
export function isPersonalKBRecoveryNotApplicable(error: any): boolean {
  const status = error?.status ?? error?.response?.status
  if (status !== 403) return false
  const reason = knowledgeAssetErrorReason(error)
  if (reason) return PERSONAL_RECOVERY_NOT_APPLICABLE_REASONS.has(reason)
  const code = error?.error?.code ?? error?.response?.data?.error?.code
  const message = error?.error?.message ?? error?.message ?? error?.response?.data?.error?.message
  return code === 1002 && message === '当前无权操作此个人知识库'
}
