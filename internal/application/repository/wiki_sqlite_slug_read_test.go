package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiSQLiteOrdinarySlugReadGenuineProofAndCompletion(t *testing.T) {
	for _, mode := range []string{"healthy", "missing_receipt", "corrupt_receipt", "source", "hold", "epoch", "source_revoked", "final_missing_receipt", "final_source", "final_hold", "final_epoch", "cancel", "final_cancel", "final_operational"} {
		t.Run(mode, func(t *testing.T) {
			db, repo, current, _ := assetWikiRevokedBrowserFixture(t, true)
			require.False(t, repository.WikiDocumentSelectionForKB("public-two"))
			base := types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
			ctx, cancel := context.WithCancel(base)
			defer cancel()
			failure := errors.New("ordinary slug output dependency failed")
			mutate := func(tx *gorm.DB, kind string) {
				t.Helper()
				switch kind {
				case "missing_receipt":
					require.NoError(t, tx.Exec("DELETE FROM task_pending_ops WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "corrupt_receipt":
					require.NoError(t, tx.Exec("UPDATE task_pending_ops SET payload='{}' WHERE scope=?", types.WikiAssetMetadataAttestationScope).Error)
				case "source":
					require.NoError(t, tx.Exec("UPDATE chunks SET content='DRIFTED_CURRENT_B' WHERE id='browser-b-chunk'").Error)
				case "hold":
					require.NoError(t, tx.Exec("UPDATE knowledge_asset_wiki_holds SET resolved_at=NULL WHERE page_id=?", current.ID).Error)
				case "epoch":
					require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id='browser-current-b'").Error)
				case "source_revoked":
					require.NoError(t, tx.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id='browser-b-source'").Error)
				case "cancel":
					cancel()
				}
			}
			outputReached := 0
			if strings.HasPrefix(mode, "final_") {
				const callback = "test:ordinary_slug_completion"
				require.NoError(t, db.Callback().Query().After("gorm:after_query").Register(callback, func(tx *gorm.DB) {
					page, ok := tx.Statement.Dest.(*types.WikiPage)
					if !ok || tx.Error != nil || page.ID != current.ID ||
						!strings.Contains(tx.Statement.SQL.String(), "knowledge_base_id = ? AND slug = ?") {
						return
					}
					outputReached++
					if mode == "final_operational" {
						_ = tx.AddError(failure)
						return
					}
					// Actual output is already buffered, but has not escaped the
					// typed repository operation. Final proof must recheck drift.
					mutate(tx.Session(&gorm.Session{NewDB: true}), strings.TrimPrefix(mode, "final_"))
				}))
				t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(callback)) })
			} else {
				mutate(db, mode)
			}
			page, err := repo.GetBySlug(ctx, "public-two", current.Slug)
			if mode == "healthy" {
				require.NoError(t, err)
				require.NotNil(t, page)
				require.Equal(t, current.ID, page.ID)
				require.Equal(t, "FRESH_B_ONLY_BODY", page.Content)
				require.Equal(t, types.StringArray{"browser-current-b"}, page.SourceRefs)
				return
			}
			if strings.HasPrefix(mode, "final_") {
				require.Equal(t, 1, outputReached, "real repaired output must reach completion boundary")
			}
			require.Error(t, err)
			require.Nil(t, page, "proof, cancellation and operational failures must discard buffered output")
			if mode == "cancel" || mode == "final_cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "final_operational" {
				require.ErrorIs(t, err, failure)
			}
		})
	}
}
