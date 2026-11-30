//go:build portal_tx_final_probe

package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPortalTxFinalContextRejectsOpaqueInheritedOwners(t *testing.T) {
	require.True(t, PortalTxFinalProbeContextSupported(context.Background()))
	require.False(t, PortalTxFinalProbeContextSupported(nil))
	for _, key := range []any{
		exactDocumentScopeKey{}, exactPublishedScopeKey{}, feishuSourceReadGuardKey{},
		feishuSourceCommitGuardKey{}, wikiVerifiedReadKey{},
		legacyWikiCleanupKey{}, legacyKBAdminMetadataKey{},
	} {
		require.False(t, PortalTxFinalProbeContextSupported(context.WithValue(context.Background(), key, true)))
	}
	require.False(t, PortalTxFinalProbeContextSupported(WithLegacyFullReconciliation(context.Background())))
}
