package access

import (
	"context"
	"database/sql"
	"math"

	"github.com/Tencent/WeKnora/internal/types"
)

// PortalManifestRetriever applies live authorization before selecting the top results.
// This explicit capability must put the complete ordinary/current policy
// relation BEFORE its SQL TopK. A legacy Retrieve method is never a fallback.
type PortalManifestRetriever interface {
	RetrievePortalManifest(context.Context, *PortalManifestGrant, types.RetrieveParams) ([]*types.RetrieveResult, error)
}

// AuthorizesSQLPool checks that retrieval uses the pool that issued the grant.
// A native driver must prove the same root pool as the store that issued the
// grant. Engine labels, tenant IDs and equal digests do not bind a database.
func (g *PortalManifestGrant) AuthorizesSQLPool(pool *sql.DB) bool {
	if g == nil || pool == nil {
		return false
	}
	store, ok := g.store.(interface{ PortalManifestSQLPool() *sql.DB })
	return ok && !nilManifestDependency(store) && store.PortalManifestSQLPool() == pool
}

// ResourceIdentity returns the tenant and knowledge base bound to the grant.
func (g *PortalManifestGrant) ResourceIdentity() (uint64, string) {
	if g == nil {
		return 0, ""
	}
	return g.request.TenantID, g.request.KBID
}

// PrepareRetrieval checks the search parameters, grant and any explicit document selection.
func (g *PortalManifestGrant) PrepareRetrieval(
	ctx context.Context,
	engine types.RetrieverEngineType,
	p types.RetrieveParams,
) (types.RetrieveParams, error) {
	if ctx == nil || g == nil || engine != types.PostgresRetrieverEngineType || p.TopK < 1 || p.TopK > 100 ||
		len(p.Query) > 4096 ||
		len(p.KnowledgeIDs) > MaxDocumentAllowSet ||
		len(p.TagIDs) > 0 ||
		p.AdditionalParams != nil ||
		len(p.ExcludeGeneratedQuestionKBIDs) > 0 ||
		math.IsNaN(p.Threshold) ||
		math.IsInf(p.Threshold, 0) {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if len(p.ExcludeKnowledgeIDs) > 0 || len(p.ExcludeChunkIDs) > 0 || p.KnowledgeType != "" {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if p.RetrieverType != types.KeywordsRetrieverType && p.RetrieverType != types.VectorRetrieverType {
		return types.RetrieveParams{}, ErrDocumentFilterDenied
	}
	if p.RetrieverType == types.VectorRetrieverType {
		if len(p.Embedding) == 0 || len(p.Embedding) > 4096 {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
		for _, v := range p.Embedding {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return types.RetrieveParams{}, ErrDocumentFilterDenied
			}
		}
	}
	for _, kb := range p.KnowledgeBaseIDs {
		if kb != g.request.KBID {
			return types.RetrieveParams{}, ErrDocumentFilterDenied
		}
	}
	ctx = WithoutPortalSnapshotReads(ctx)
	if err := g.Revalidate(ctx); err != nil {
		return types.RetrieveParams{}, err
	}
	if len(p.KnowledgeIDs) > 0 {
		if err := g.MatchesDocuments(ctx, p.KnowledgeIDs); err != nil {
			return types.RetrieveParams{}, err
		}
	}
	if err := g.reader.Base.CheckDocumentReadBase(
		ctx, g.request.TenantID, g.request.KBID, types.DocumentSearch, true,
	); err != nil {
		return types.RetrieveParams{}, err
	}
	p.KnowledgeBaseIDs = []string{g.request.KBID}
	return p, nil
}

// Retrieve runs a manifest-aware search and rechecks the returned document IDs.
func (g *PortalManifestGrant) Retrieve(
	ctx context.Context,
	engine DocumentRetriever,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	capability, ok := engine.(PortalManifestRetriever)
	if !ok || nilManifestDependency(engine) {
		return nil, ErrDocumentFilterDenied
	}
	p, err := g.PrepareRetrieval(ctx, engine.EngineType(), p)
	if err != nil {
		return nil, err
	}
	groups, err := capability.RetrievePortalManifest(ctx, g, p)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	explicit := map[string]bool{}
	for _, id := range p.KnowledgeIDs {
		explicit[id] = true
	}
	ids := []string{}
	count := 0
	for _, group := range groups {
		if group == nil || group.Error != nil || group.RetrieverEngineType != types.PostgresRetrieverEngineType ||
			group.RetrieverType != p.RetrieverType {
			return nil, ErrDocumentFilterDenied
		}
		for _, row := range group.Results {
			count++
			if row == nil || row.KnowledgeBaseID != g.request.KBID || row.KnowledgeID == "" || row.ChunkID == "" ||
				row.SourceID != row.ChunkID ||
				row.SourceType != types.ChunkSourceType ||
				count > p.TopK ||
				len(explicit) > 0 && !explicit[row.KnowledgeID] {
				return nil, ErrDocumentFilterDenied
			}
			if !seen[row.KnowledgeID] {
				seen[row.KnowledgeID] = true
				ids = append(ids, row.KnowledgeID)
			}
		}
	}
	if len(ids) > 0 {
		err = g.MatchesDocuments(ctx, ids)
	} else {
		err = g.Revalidate(ctx)
	}
	if err != nil {
		return nil, err
	}
	return groups, nil
}
