package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Uses the existing real-migration Wiki fixture. WIKI_SELECTION_NATIVE_TEST
// selects its isolated PostgreSQL variant; no production connection is used.
func TestWikiAssetRepairUsesCurrentSourcesAndAtomicPublication(t *testing.T) {
	for _, mode := range []string{"success", "provider_failure", "source_revocation"} {
		t.Run(mode, func(t *testing.T) {
			db, svc, old := wikiPublishedSourceRefreshFixture(t, true)
			db, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			svc.wikiService.(*wikiPageService).repo = repository.NewWikiPageRepository(db)
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
			records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "model-repair-trash", Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}}})
			require.NoError(t, err)
			require.NoError(t, db.Exec("UPDATE chunks SET content=? WHERE knowledge_id=?", "CURRENT_VERIFIED_B_CONTRIBUTION", "other-current").Error)
			digest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID, OperationID: "model-repair-restore", ExpectedVersion: 1, ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true}
			_, err = recycle.New(db).BeginRestore(ctx, restore)
			require.NoError(t, err)
			restore.ExpectedVersion++
			_, err = recycle.New(db).FinishRestore(ctx, restore)
			require.NoError(t, err)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				return repository.ReconcileRestoredAssetWiki(ctx, tx, 1, "public-two", source.ID)
			}))
			work, err := svc.personalWikiProofContext(ctx, "public-two", source.ID)
			require.NoError(t, err)
			updates := reconcileWikiDerivedRefresh(work, WikiPendingOp{KnowledgeID: source.ID, Op: WikiOpIngest, DerivedRefreshOnly: true}, nil)
			require.Len(t, updates, 1)
			model := &derivedRefreshModel{answer: `{"supported":true,"summary":"Verified current facts","markdown":"# Before\n\nNEW_VERIFIED_BODY"}`}
			model.fail = mode == "provider_failure"
			if mode == "source_revocation" {
				model.hook = func() {
					require.NoError(t, db.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id=?", "other-current").Error)
				}
			}
			var result *types.WikiPage
			changed, _, _, err := svc.refreshDerivedWikiPage(work, model, "public-two", old.Slug, updates, 1, nil, &result)
			require.Equal(t, 1, model.calls)
			require.NotEmpty(t, model.messages)
			for _, message := range model.messages {
				require.NotContains(t, message.Content, old.Content)
			}
			require.Contains(t, model.messages[0].Content, "CURRENT_VERIFIED_B_CONTRIBUTION")
			var visible types.WikiPage
			if mode != "success" {
				require.Error(t, err)
				require.False(t, changed)
				require.ErrorIs(t, db.First(&visible, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
				return
			}
			require.NoError(t, err)
			require.True(t, changed)
			require.NoError(t, db.First(&visible, "id=?", old.ID).Error)
			require.Equal(t, types.WikiPageStatusPublished, visible.Status)
			require.Contains(t, visible.Content, "NEW_VERIFIED_BODY")
			var remaining int64
			require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NULL", old.ID).Count(&remaining).Error)
			require.Zero(t, remaining)
			require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair' AND op='repair'").Count(&remaining).Error)
			require.Zero(t, remaining)
			require.NoError(t, svc.publishDraftPages(work, "public-two", []string{old.Slug}))
		})
	}
}
