package repository_test

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestAssetWikiDefaultOffRefreshAfterResolvedOrDeletedHolds(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "live_resolved_holds"
		if deleted {
			name = "all_held_pages_deleted"
		}
		t.Run(name, func(t *testing.T) {
			db, repo, current, source := assetWikiRevokedBrowserFixture(t, true)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			if deleted {
				deleteCtx := types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
				require.NoError(t, repository.WithRegenerableWikiPageDelete(deleteCtx, repo, current,
					func(pages interfaces.WikiPageRepository) error {
						return pages.Delete(deleteCtx, "public-two", current.Slug)
					}))
			}
			active, err := repository.WikiAssetRetentionActive(ctx, repo, "public-two")
			require.NoError(t, err)
			require.Equal(t, !deleted, active, "retention metadata only describes live retained pages")
			required, err := repository.WikiAssetGenerationProofRequired(ctx, repo, "public-two")
			require.NoError(t, err)
			require.True(t, required, "persisted source restriction still requires current producer proof")
			require.False(t, repository.WikiDocumentSelectionForKB("public-two"),
				"default-off configuration is unchanged")
			require.NoError(t, db.Create(&types.Knowledge{
				ID: "normal-upload-c", TenantID: 1, KnowledgeBaseID: "public-two", Type: "file", Channel: "web",
				Title: "New ordinary C", ParseStatus: "finalizing", EnableStatus: "enabled",
			}).Error)
			require.NoError(t, db.Create(&types.Chunk{
				ID: "normal-upload-c-chunk", TenantID: 1, KnowledgeBaseID: "public-two", KnowledgeID: "normal-upload-c",
				Content: "NORMAL_CURRENT_C_SOURCE", ChunkType: "text", ContentRevision: 1, IsEnabled: true,
			}).Error)
			work, selection, err := repository.BeginWikiDocumentRefreshGeneration(
				ctx, repo, "public-two", "normal-upload-c")
			require.NoError(t, err)
			require.True(t, selection.Eligible["normal-upload-c"])
			require.NotContains(t, selection.Eligible, source.ID)
			currentC, err := repository.NewKnowledgeRepository(db).GetKnowledgeByID(work, 1, "normal-upload-c")
			require.NoError(t, err, "the existing producer Knowledge.AfterFind path must admit current C")
			require.Equal(t, "New ordinary C", currentC.Title)
			var invalidDuringGeneration types.Knowledge
			require.Error(t, db.WithContext(work).First(&invalidDuringGeneration, "id=?", source.ID).Error,
				"the normal upload proof must not grant revoked source A")

			require.Empty(t, repository.WikiDerivedRefreshTargets(work, "normal-upload-c"),
				"an unrelated normal upload cannot reopen deleted or settled historical pages")
			next := &types.WikiPage{
				ID: "normal-c-summary", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "summary/normal-c", Title: "C", PageType: "summary", Status: "published", Version: 1,
				Content: "CURRENT_C_VERIFIED_BODY", Summary: "Current C",
				SourceRefs:     types.StringArray{"normal-upload-c"},
				LastEditSource: types.WikiEditSourcePipeline,
			}
			traced, _ := repository.StartWikiInputTrace(work, "normal-upload-c")
			require.NoError(t, repo.Create(traced, next))
			// Ordinary HTTP serving keeps its existing local policy and private/source
			// guards; no selected-browser switch or machine proof is supplied here.
			web := types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
			visible, err := repo.GetBySlug(web, "public-two", next.Slug)
			require.NoError(t, err)
			require.Equal(t, next.Content, visible.Content)
			var invalidSource types.Knowledge
			require.Error(t, db.WithContext(web).First(&invalidSource, "id=?", source.ID).Error)
			require.NoError(t, types.CheckLegacyReadScope(db.WithContext(web)))
			if deleted {
				_, err = repo.GetBySlug(web, "public-two", current.Slug)
				require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
			} else {
				kept, err := repo.GetBySlug(web, "public-two", current.Slug)
				require.NoError(t, err)
				require.Equal(t, "FRESH_B_ONLY_BODY", kept.Content)
			}
		})
	}
}
