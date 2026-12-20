package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Exercise the actual service, native backlink store, retained revisions and
// chunk repository. Only the model response is the existing offline producer
// fixture; all generation, parsing, publication and receipt work is real.
func TestWikiAssetDeleteOwnedServiceIntegration(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		t.Setenv("WIKI_SELECTION_NATIVE_TEST", "false") // isolated real SQLite only
		db, ingest, original := wikiPublishedSourceFixtureInputs(t, true, nil, false)
		var revisionGuard int64
		require.NoError(t, db.Raw("SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name='knowledge_asset_wiki_revision_delete'").Scan(&revisionGuard).Error)
		t.Logf("SERVICE_DELETE_SCHEMA revision_delete_trigger=%d", revisionGuard)
		require.EqualValues(t, 1, revisionGuard, "real migrated native history-retention guard must survive fixture setup")
		db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
		db, err := types.EnableAssetLifecycleGuards(db)
		require.NoError(t, err)
		require.Equal(t, "sqlite", db.Name())
		pages := ingest.wikiService.(*wikiPageService)
		pages.repo = repository.NewWikiPageRepository(db)
		pages.chunkRepo = repository.NewChunkRepository(db)
		ingest.chunkRepo = pages.chunkRepo
		ingest.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
		ctx := types.WithExecutionTenant(context.Background(), 1)
		const kb, targetID, targetSlug, neighborSlug = "public-two", "service-owned-delete", "index", "summary/healthy-b"
		// Seed a real persisted retrieval chunk through the actual repository.
		// Wiki chunks are excluded from producer source text. Create it before
		// capturing any source generation/epochs; no receipt is patched later.
		require.NoError(t, pages.chunkRepo.CreateChunks(ctx, []*types.Chunk{{
			ID: "wp-" + targetID, TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: "other-current",
			ChunkType: types.ChunkTypeWikiPage, Content: "SYNCED_WIKI_DELETE_CONTROL", IsEnabled: true,
		}}))
		neighborWork, err := ingest.personalWikiProofContext(ctx, kb, "other-current")
		require.NoError(t, err)
		neighborTrace, _ := repository.StartWikiInputTrace(neighborWork, "other-current")
		neighbor, err := pages.CreatePage(neighborTrace, &types.WikiPage{
			ID: "service-delete-neighbor", TenantID: 1, KnowledgeBaseID: kb, Slug: neighborSlug,
			Title: "Healthy B", PageType: types.WikiPageTypeSummary, Content: "CURRENT_B_NEIGHBOR", Summary: "CURRENT_B_INDEX_INPUT",
			SourceRefs: types.StringArray{"other-current"},
		})
		require.NoError(t, err)
		initial, err := ingest.personalWikiProofContext(ctx, kb, "public-two-doc", "other-current")
		require.NoError(t, err)
		trace, _ := repository.StartWikiInputTrace(initial, "public-two-doc", "other-current")
		target, err := pages.CreatePage(trace, &types.WikiPage{
			ID: targetID, TenantID: 1, KnowledgeBaseID: kb, Slug: targetSlug, Title: "Index",
			PageType: types.WikiPageTypeIndex, Content: "INITIAL_PIPELINE_DELETE_BODY [[" + neighborSlug + "]]",
			SourceRefs: types.StringArray{"public-two-doc", "other-current"},
		})
		require.NoError(t, err)
		require.Equal(t, types.WikiEditSourcePipeline, target.LastEditSource)
		require.Empty(t, target.LastEditorID)
		var source types.Knowledge
		require.NoError(t, db.WithContext(ctx).First(&source, "id=?", "public-two-doc").Error)
		_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
			TenantID: 1, KBID: kb, ActorID: "A", OperationID: "service-delete-trash",
			Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
		})
		require.NoError(t, err)
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			return repository.QueueAssetWikiRepairs(ctx, tx, 1, kb, source.ID)
		}))
		work, err := ingest.personalWikiProofContext(ctx, kb, "other-current")
		require.NoError(t, err)
		indexTarget, held, err := repository.WikiAssetIndexTarget(work, pages.repo, kb)
		require.NoError(t, err)
		require.True(t, held)
		require.NotNil(t, indexTarget)
		require.Equal(t, targetID, indexTarget.ID)
		inputs, sources, err := repository.WikiAssetIndexInputs(work, pages.repo, kb)
		require.NoError(t, err)
		require.Len(t, inputs, 1)
		require.Equal(t, neighbor.ID, inputs[0].ID)
		require.Equal(t, types.StringArray{"other-current"}, sources)
		// Use the real separate index protocol. Fresh concept output correctly
		// forbids internal links; no concept parser/receipt is weakened here.
		model := &derivedRefreshModel{answer: "CURRENT_B_ONLY_INDEX [[" + neighborSlug + "]]"}
		handled, err := ingest.rebuildAssetWikiIndex(work, model, WikiIngestPayload{TenantID: 1, KnowledgeBaseID: kb}, "en", "")
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, 1, model.calls)
		for _, message := range model.messages {
			require.NotContains(t, message.Content, "INITIAL_PIPELINE_DELETE_BODY")
			require.NotContains(t, message.Content, "SYNCED_WIKI_DELETE_CONTROL")
		}
		web := func() context.Context {
			return types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
		}
		require.False(t, repository.WikiDocumentSelectionForKB(kb))
		visible, err := pages.GetPageBySlug(web(), kb, targetSlug)
		require.NoError(t, err)
		require.Equal(t, targetID, visible.ID)
		require.Equal(t, 2, visible.Version)
		require.Equal(t, types.WikiPageTypeIndex, visible.PageType)
		require.Equal(t, types.WikiPageStatusPublished, visible.Status)
		require.Contains(t, visible.OutLinks, neighborSlug)
		require.Equal(t, types.StringArray{"other-current"}, visible.SourceRefs)
		require.Equal(t, types.WikiEditSourcePipeline, visible.LastEditSource)
		require.Empty(t, visible.LastEditorID)
		affected, err := types.WikiAssetMetadataAffected(db, visible)
		require.NoError(t, err)
		require.True(t, affected, "healthy service case must reach a genuinely affected current receipt")
		linked, err := pages.GetPageBySlug(web(), kb, neighborSlug)
		require.NoError(t, err)
		require.Equal(t, neighbor.ID, linked.ID)
		require.Contains(t, linked.InLinks, targetSlug, "actual CreatePage/updateInLinks must establish backlink")
		count := func(table, predicate string, args ...any) int64 {
			t.Helper()
			var n int64
			require.NoError(t, db.Table(table).Where(predicate, args...).Count(&n).Error)
			return n
		}
		holdsBefore := count("knowledge_asset_wiki_holds", "page_id=?", targetID)
		require.Positive(t, holdsBefore)
		chunkCount := func() int64 {
			t.Helper()
			var n int64
			require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NULL", "wp-"+targetID).Scan(&n).Error)
			return n
		}
		require.EqualValues(t, 1, chunkCount(), "actual retrieval chunk must exist before deletion")
		var revisionsBefore int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&revisionsBefore).Error)
		require.Positive(t, revisionsBefore)
		t.Log("SERVICE_DELETE_GENUINE_STAGE affected_read_backlink_history_hold_ready")
		deleteErr := pages.DeletePage(web(), kb, targetSlug)
		if deleteErr != nil {
			// Preserve evidence of atomic rollback at the actual first service
			// failure; this does not turn the healthy acceptance into success.
			var live, history int64
			require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", targetID).Scan(&live).Error)
			require.EqualValues(t, 1, live)
			require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&history).Error)
			require.Equal(t, revisionsBefore, history)
			require.EqualValues(t, 1, chunkCount())
			linked, readErr := pages.GetPageBySlug(web(), kb, neighborSlug)
			require.NoError(t, readErr)
			require.Contains(t, linked.InLinks, targetSlug)
		}
		require.NoError(t, deleteErr, "actual healthy affected DeletePage must complete all native callbacks")
		_, err = pages.GetPageBySlug(web(), kb, targetSlug)
		require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
		linked, err = pages.GetPageBySlug(web(), kb, neighborSlug)
		require.NoError(t, err)
		require.NotContains(t, linked.InLinks, targetSlug)
		require.Zero(t, chunkCount(), "real chunk repository must remove synced retrieval chunk")
		var softDeleted int64
		require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NOT NULL", "wp-"+targetID).Scan(&softDeleted).Error)
		require.EqualValues(t, 1, softDeleted, "normal chunk deletion retains the soft-deleted physical row")
		require.Equal(t, holdsBefore, count("knowledge_asset_wiki_holds", "page_id=?", targetID))
		var retained int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&retained).Error)
		require.Equal(t, revisionsBefore, retained, "held historical snapshots remain protected")
		var untouched int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", original.ID).Scan(&untouched).Error)
		require.EqualValues(t, 1, untouched)
		currentSource, err := repository.NewKnowledgeRepository(db).GetKnowledgeByID(web(), 1, "other-current")
		require.NoError(t, err)
		require.Equal(t, "other-current", currentSource.ID)
		var denied types.Knowledge
		require.Error(t, db.WithContext(web()).First(&denied, "id=?", source.ID).Error)
		require.Empty(t, denied.ID)
		require.Empty(t, denied.Title)
	})
}
