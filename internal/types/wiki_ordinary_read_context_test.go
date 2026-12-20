package types

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiOrdinaryReadContextRejectsCapabilities(t *testing.T) {
	// Every key in the shared native deny list, plus the issued namespace marker.
	// No DB or owner constructor participates in this pure refusal boundary.
	keys := []any{ordinaryTaskReadKey{}, kbDeletionMetadataKey{}, evaluationCorpusScopeKey{}, legacyWikiCleanupKey{}, legacyKBAdminMetadataKey{}, exactDocumentScopeKey{}, exactPublishedScopeKey{}, wikiVerifiedReadKey{}, privateKBOwnerFactKey{}, syncExecutionContextKey{}, knowledgeBaseCatalogKey{}, wikiNativeOperationKey{}, wikiNativeExecutionKey{}, wikiMetadataSnapshotKey{}, wikiMetadataProbeKey{}, wikiMetadataSelectedKey{}, wikiMetadataStagingKey{}, wikiMetadataVerifiedPhaseKey{}, wikiMetadataOutputKey{}, TenantAPIKeyScopeContextKey, SystemAdminContextKey, privateKBCreationKey{}, knowledgeProcessingMetadataKey{}, knowledgeDeletionMetadataKey{}, nativeKBContextKey{}, nativeNContextKey{}}
	for n, key := range keys {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			for _, value := range []any{false, 0, (*int)(nil), struct{}{}, []string{"malformed"}} {
				require.ErrorIs(t, CheckWikiOrdinaryReadContext(context.WithValue(context.Background(), key, value)), ErrNativeWikiNamespaceN)
			}
		})
	}
	require.ErrorIs(t, CheckWikiOrdinaryReadContext(context.WithValue(context.Background(), nativeNContextKey{}, &nativeNMarker{})), ErrNativeWikiNamespaceN)
	require.ErrorIs(t, CheckWikiOrdinaryReadContext(nil), ErrNativeWikiKBNilContext)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, CheckWikiOrdinaryReadContext(ctx), context.Canceled)
	// A successful predicate alone is deliberately not Web authentication.
	require.NoError(t, CheckWikiOrdinaryReadContext(context.Background()))
}
