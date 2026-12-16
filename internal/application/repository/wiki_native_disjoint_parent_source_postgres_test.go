package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Separate from the immutable managed-source late-transition cases: A is
// already restricted before B is proved. Both closures come from normal
// production generation, and C remains a distinct healthy same-KB control.
// This requires genuine PostgreSQL managed publication, not synthetic seals
// or a fabricated SQLite publication attempt.
// It proves original per-document lifecycle/source/channel and the row-bound SHA-256
// closure only. Full-row source-scope bridge coverage is still pending V10;
// no nil guard or local mode substitutes for that separate production path.
func TestWikiOriginalDisjointParentManagedSourcePostgres(t *testing.T) {
	f := wikiNativeManagedPublicationPG(t)
	bID := uuid.NewString()
	require.NoError(t, f.db.Create(&types.Knowledge{
		ID: bID, TenantID: f.tenant, KnowledgeBaseID: f.kb,
		Title: "Independent B", Type: "file", Channel: types.ChannelWeb,
		ParseStatus: "completed", EnableStatus: "enabled",
	}).Error)
	require.NoError(t, f.db.Create(&types.Chunk{
		ID: uuid.NewString(), TenantID: f.tenant, KnowledgeBaseID: f.kb,
		KnowledgeID: bID, Content: "Independent B child source", ChunkType: types.ChunkTypeText, IsEnabled: true,
	}).Error)
	repo := NewWikiPageRepository(f.db)
	producer, _, err := BeginWikiDocumentRefreshGeneration(
		types.WithExecutionTenant(context.Background(), f.tenant), repo, f.kb, bID,
	)
	require.NoError(t, err)
	traced, trace := StartWikiInputTrace(producer, bID)
	require.NotNil(t, trace)
	child := &types.WikiPage{
		ID: uuid.NewString(), TenantID: f.tenant, KnowledgeBaseID: f.kb,
		Slug: "concept/independent-b-child", Title: "Independent B child", ParentSlug: f.root.Slug,
		Content: "Independent B child source-supported body", PageType: "concept",
		Status: "published", Version: 1, SourceRefs: types.StringArray{bID}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(traced, child), "use the real selected generation and normal repository seal writer")
	// Inspect persisted identities and complete producer closures, not merely
	// supplied SourceRefs or the in-memory generation trace.
	var saved []*types.WikiPage
	require.NoError(t, f.db.Raw(`SELECT * FROM wiki_pages WHERE tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL LIMIT 2`,
		f.tenant, f.kb, child.ID).Scan(&saved).Error)
	require.Len(t, saved, 1)
	child = saved[0]
	require.Equal(t, f.root.Slug, child.ParentSlug)
	closure := func(page *types.WikiPage) map[string]bool {
		t.Helper()
		var seal WikiMCPProvenance
		require.NoError(t, f.db.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", page.ID, f.tenant, f.kb).Take(&seal).Error)
		ids, err := wikiSelectedSealSources(seal.SourceVersions)
		require.NoError(t, err)
		return ids
	}
	require.Equal(t, map[string]bool{bID: true}, closure(child))
	require.Equal(t, map[string]bool{f.resource.KnowledgeID: true}, closure(f.root))
	cClosure := closure(f.c)
	require.Len(t, cClosure, 1)
	require.NotContains(t, cClosure, bID)
	require.NotContains(t, cClosure, f.resource.KnowledgeID)
	web := func() context.Context {
		ctx := types.WithCaller(context.Background(), types.Caller{TenantID: f.tenant, UserID: "native-disjoint-reader", Role: types.TenantRoleViewer})
		return types.WithExecutionTenant(types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "native-disjoint-reader"}), f.tenant)
	}
	n, err := f.originalSourceTree(web(), child, nil)
	require.NoError(t, err)
	require.Equal(t, 4, n, "B child plus the genuine three-node A ancestry are initially valid")
	for _, mode := range []string{"resource_hold", "resource_revoked", "datasource_hold", "datasource_revoked"} {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, f.change(f.db, mode))
			t.Cleanup(func() {
				require.NoError(t, f.change(f.db, "resource_active"))
				require.NoError(t, f.change(f.db, "datasource_active"))
			})
			// A's restriction is committed before ANY B proof. The production
			// root proof must succeed independently and the recursive traversal
			// must then refuse at the actual A-only parent, not at B.
			require.NoError(t, f.db.WithContext(types.WithAssetReadScope(web())).Transaction(func(tx *gorm.DB) error {
				if err := types.CheckLegacySourceRead(tx, bID, f.kb); err != nil {
					return err
				}
				proof, err := wikiPageReadProof(tx, f.kb, child)
				if err != nil {
					return err
				}
				return verifyWikiSourceProof(tx, child, proof, true, map[string]bool{bID: true})
			}))
			n, err := f.originalSourceTree(web(), child, nil)
			require.ErrorIs(t, err, wikiNativeManagedRestrictionError(mode))
			require.Equal(t, 1, n, "the already-restricted disjoint parent must be denied after the healthy B child")
			n, err = f.originalSourceTree(web(), f.c, nil)
			require.NoError(t, err)
			require.Equal(t, 1, n, "distinct same-KB C remains healthy while A is restricted")
		})
	}
	n, err = f.originalSourceTree(web(), child, nil)
	require.NoError(t, err)
	require.Equal(t, 4, n)
}
