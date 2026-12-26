package retriever

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// RetrievePortalManifest retrieves only through the explicit manifest capability.
// Optional capability; there is deliberately no legacy Retrieve fallback.
func (v *KeywordsVectorHybridRetrieveEngineService) RetrievePortalManifest(
	ctx context.Context,
	g *access.PortalManifestGrant,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	if v == nil || v.engineType != types.PostgresRetrieverEngineType {
		return nil, access.ErrDocumentFilterDenied
	}
	capability, ok := v.indexRepository.(access.PortalManifestRetriever)
	if !ok {
		return nil, access.ErrDocumentFilterDenied
	}
	return capability.RetrievePortalManifest(ctx, g, p)
}
