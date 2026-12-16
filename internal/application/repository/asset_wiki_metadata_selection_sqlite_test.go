package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Genuine producer fixture: production A+B seal -> actual A lifecycle ->
// targeted parsed B-only output -> actual private issuer. No synthetic hash,
// copied receipt, trigger disable, model mock or observed-row certification.
func TestWikiMetadataSQLiteGenuineIssuerBeforeCountAndSourceContentProof(t *testing.T) {
	for _, mode := range []string{"current", "conservative_kb_scope", "same_epoch_content", "wrong_seal", "source_revoked", "final_same_epoch_content"} {
		t.Run(mode, func(t *testing.T) {
			db, repo, page, _ := assetWikiRevokedBrowserFixture(t, false)
			var epoch struct {
				Generation  int64
				Incarnation string
			}
			require.NoError(t, db.Raw("SELECT generation,incarnation FROM document_access_epochs WHERE knowledge_id='browser-current-b'").Scan(&epoch).Error)
			changeContent := func(tx *gorm.DB) {
				t.Helper()
				// Adversarial stale-epoch replay NEGATIVE only. All production
				// triggers execute and remain installed; no valid seal/receipt is
				// forged. Content must still be independently verified when an
				// epoch alone happens to agree with the original receipt.
				require.NoError(t, tx.Exec("UPDATE chunks SET content='CHANGED_CURRENT_SOURCE_BYTES' WHERE id='browser-b-chunk'").Error)
				require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=?,incarnation=? WHERE knowledge_id='browser-current-b'", epoch.Generation, epoch.Incarnation).Error)
				var current struct {
					Generation  int64
					Incarnation string
				}
				require.NoError(t, tx.Raw("SELECT generation,incarnation FROM document_access_epochs WHERE knowledge_id='browser-current-b'").Scan(&current).Error)
				require.Equal(t, epoch, current)
			}
			switch mode {
			case "same_epoch_content":
				changeContent(db)
			case "wrong_seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?", "wrong", page.ID).Error)
			case "source_revoked":
				require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id='browser-b-source'").Error)
			}
			base := documentaccess.Web("A", 1)
			if mode != "conservative_kb_scope" {
				// Existing local browser serving mode is established before the
				// owner, not invented by preflight. Explicit source revocation
				// and complete ordinary proof remain mandatory in that mode.
				base = types.WithLocalSourceContentRead(base)
			}
			ctx := repository.WithWikiInteractiveRead(base)
			var buffered int64
			err := repository.WithWikiInteractiveSnapshot(ctx, repo,
				func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
					query := tx.WithContext(scoped).Model(&types.WikiPage{}).
						Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "public-two", page.ID)
					prepared, err := repository.PrepareSQLiteWikiMetadataForTest(query)
					if err != nil {
						return err
					}
					if err := prepared.Count(&buffered).Error; err != nil {
						return err
					}
					var pages []*types.WikiPage
					if err := prepared.Order("id").Find(&pages).Error; err != nil {
						return err
					}
					if mode == "current" || mode == "final_same_epoch_content" {
						require.EqualValues(t, 1, buffered)
						require.Len(t, pages, 1)
						require.Equal(t, page.ID, pages[0].ID)
						require.Equal(t, types.StringArray{"browser-current-b"}, pages[0].SourceRefs)
						require.NotContains(t, pages[0].Content, "PRIVATE_A")
					} else {
						require.Zero(t, buffered)
						require.Empty(t, pages)
					}
					if mode == "final_same_epoch_content" {
						changeContent(tx)
					}
					return nil
				})
			if mode == "final_same_epoch_content" {
				require.Error(t, err, "outer owner must discard the already-buffered count/body")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestWikiMetadataSQLiteGenuineParentProofAndDependencyFailure(t *testing.T) {
	for _, mode := range []string{"current", "parent_seal_changed", "parent_dependency"} {
		t.Run(mode, func(t *testing.T) {
			db, repo, page, _ := assetWikiRevokedBrowserFixtureParent(t, false, true)
			if mode == "parent_seal_changed" {
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256='wrong' WHERE page_id='browser-parent'").Error)
			}
			parentQueries := 0
			failure := errors.New("synthetic parent ordinary-source dependency failure")
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:metadata_parent_ordinary", func(tx *gorm.DB) {
				seal, ok := tx.Statement.Dest.(*repository.WikiMCPProvenance)
				if ok && seal.PageID == "browser-parent" {
					parentQueries++
					if mode == "parent_dependency" {
						_ = tx.AddError(failure)
					}
				}
			}))
			ctx := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(documentaccess.Web("A", 1)))
			var buffered int64
			err := repository.WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
				query := tx.WithContext(scoped).Model(&types.WikiPage{}).Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "public-two", page.ID)
				prepared, err := repository.PrepareSQLiteWikiMetadataForTest(query)
				if err != nil {
					return err
				}
				return prepared.Count(&buffered).Error
			})
			if mode == "parent_dependency" {
				require.ErrorIs(t, err, failure)
				require.Positive(t, parentQueries, "actual ordinary parent proof query must execute")
				return
			}
			require.NoError(t, err)
			if mode == "current" {
				require.EqualValues(t, 1, buffered)
				require.Positive(t, parentQueries, "valid parent must pass ordinary proof as well as nav hash")
			} else {
				require.Zero(t, buffered)
			}
		})
	}
}

func TestWikiMetadataSQLiteNativeOperationCountListAndAggregates(t *testing.T) {
	_, repo, page, _ := assetWikiRevokedBrowserFixture(t, false)
	ctx := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(documentaccess.Web("A", 1)))
	var buffered []*types.WikiPage
	err := repository.WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, pages interfaces.WikiPageRepository, tx *gorm.DB) error {
		parentContext := tx.Statement.Context
		found, err := pages.GetBySlug(scoped, "public-two", page.Slug)
		if err != nil {
			return err
		}
		require.Equal(t, page.ID, found.ID)
		rows, total, err := pages.List(scoped, &types.WikiPageListRequest{
			KnowledgeBaseID: "public-two", Page: 1, PageSize: 1, SortBy: "title", SortOrder: "asc",
		})
		if err != nil {
			return err
		}
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)
		require.Equal(t, page.ID, rows[0].ID)
		byType, err := pages.CountByType(scoped, "public-two")
		if err != nil {
			return err
		}
		require.EqualValues(t, 1, byType["concept"])
		require.Zero(t, byType["summary"])
		folders, err := pages.CountPagesByFolder(scoped, "public-two", nil)
		if err != nil {
			return err
		}
		require.EqualValues(t, 1, folders[""])
		require.True(t, parentContext == tx.Statement.Context,
			"derived Count/Find selection may not mutate the parent transaction context")
		buffered = rows
		return nil
	})
	require.NoError(t, err)
	require.Len(t, buffered, 1, "buffer is exposed only after owner final proof completes")
	require.Equal(t, types.StringArray{"browser-current-b"}, buffered[0].SourceRefs)
}
