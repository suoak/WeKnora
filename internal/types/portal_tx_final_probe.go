//go:build portal_tx_final_probe

package types

import "context"

// PortalTxFinalProbeContextSupported rejects source/worker capabilities whose
// opaque callbacks cannot be rebound to the invocation's transaction. It never
// strips a restriction or converts a capability into a plain-user context.
func PortalTxFinalProbeContextSupported(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	for _, key := range []any{
		exactDocumentScopeKey{}, exactPublishedScopeKey{}, feishuSourceReadGuardKey{},
		feishuSourceCommitGuardKey{}, wikiVerifiedReadKey{}, legacyWikiCleanupKey{},
		legacyKBAdminMetadataKey{},
	} {
		if ctx.Value(key) != nil {
			return false
		}
	}
	if _, worker := SyncExecutionFromContext(ctx); worker || LegacyFullReconciliation(ctx) {
		return false
	}
	return true
}
