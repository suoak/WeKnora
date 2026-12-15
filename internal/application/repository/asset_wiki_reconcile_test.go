package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetWikiRestoreRequiresCompleteCurrentProvenance(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := map[bool]string{false: "unchanged_sources", true: "changed_remaining_source"}[changed]
		t.Run(name, func(t *testing.T) {
			fixture := documentaccess.New(t)
			db, err := types.EnableAssetLifecycleGuards(fixture.DB)
			require.NoError(t, err)
			ctx := types.WithExecutionTenant(context.Background(), 99)
			repo := repository.NewWikiPageRepository(db)
			generation, err := repository.BeginWikiMCPGeneration(ctx, repo, "public-kb")
			require.NoError(t, err)
			page := &types.WikiPage{
				ID: "asset-wiki-page", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "concept/asset",
				Title: "Asset", Content: "Sealed current contributions", PageType: "concept", Status: "published",
				Version: 1, SourceRefs: types.StringArray{"public-doc", "denied-doc"},
			}
			require.NoError(t, repo.Create(generation, page))
			var document types.Knowledge
			require.NoError(t, db.First(&document, "id='public-doc'").Error)
			records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{
				TenantID: 99, KBID: "public-kb", ActorID: "C", OperationID: "wiki-test-trash",
				Items: []recycle.Selection{{ID: document.ID, UpdatedAt: document.UpdatedAt}},
			})
			require.NoError(t, err)
			var hidden types.WikiPage
			require.ErrorIs(t, db.First(&hidden, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
			if changed {
				require.NoError(t, db.Exec("UPDATE chunks SET content=? WHERE knowledge_id=?",
					"changed contribution", "denied-doc").Error)
			}
			manifest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{
				TenantID: 99, KBID: "public-kb", ActorID: "C", RecordID: records[0].ID,
				OperationID: "wiki-test-restore", ExpectedVersion: 1,
				ManifestDigest: hex.EncodeToString(manifest[:]), IndexesVerified: true,
			}
			_, err = recycle.New(db).BeginRestore(ctx, restore)
			require.NoError(t, err)
			restore.ExpectedVersion++
			_, err = recycle.New(db).FinishRestore(ctx, restore)
			require.NoError(t, err)
			require.ErrorIs(t, db.First(&hidden, "id=?", page.ID).Error, gorm.ErrRecordNotFound,
				"restoring a document alone cannot expose the old Wiki body")
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				return repository.ReconcileRestoredAssetWiki(ctx, tx, 99, "public-kb", document.ID)
			}))
			err = db.First(&hidden, "id=?", page.ID).Error
			if changed {
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, page.Content, hidden.Content)
			}
		})
	}
}
