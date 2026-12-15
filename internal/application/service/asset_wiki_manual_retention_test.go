package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type retainedWikiChunkSpy struct {
	interfaces.ChunkRepository
	deletes int
}

func (s *retainedWikiChunkSpy) DeleteChunk(context.Context, uint64, string) error {
	s.deletes++
	return nil
}

func TestAssetWikiManualDeleteRetainsBodiesRevisionsAndBacklinks(t *testing.T) {
	for _, origin := range []string{
		types.WikiEditSourceUser,
		types.WikiEditSourceAgent,
		types.WikiEditSourceRevert,
		"unknown",
		"pipeline_with_human_history",
	} {
		t.Run(origin, func(t *testing.T) {
			ctx, h, db := newWikiRevisionTestService(t)
			const kb = "manual-retention-kb"
			neighbor, err := h.svc.CreatePage(
				ctx,
				&types.WikiPage{
					TenantID:        1,
					KnowledgeBaseID: kb,
					Slug:            "concept/neighbor",
					Title:           "Neighbor",
					PageType:        "concept",
					Content:         "Neighbor",
				},
			)
			require.NoError(t, err)
			initialOrigin := origin
			if origin == "unknown" || origin == "pipeline_with_human_history" {
				initialOrigin = types.WikiEditSourceUser
			}
			page, err := h.svc.CreatePage(
				types.WithWikiEditSource(
					ctx,
					initialOrigin,
				),
				&types.WikiPage{
					TenantID:        1,
					KnowledgeBaseID: kb,
					Slug:            "concept/manual",
					Title:           "Manual",
					PageType:        "concept",
					Content:         "ORIGINAL_MANUAL_V1 [[concept/neighbor]]",
				},
			)
			require.NoError(t, err)
			next := *page
			next.Content = "ORIGINAL_MANUAL_V2 [[concept/neighbor]]"
			currentOrigin := initialOrigin
			if origin == "unknown" || origin == "pipeline_with_human_history" {
				currentOrigin = types.WikiEditSourcePipeline
			}
			page, err = h.svc.UpdatePage(types.WithWikiEditSource(ctx, currentOrigin), &next)
			require.NoError(t, err)
			if origin == "unknown" {
				require.NoError(
					t,
					db.Model(&types.WikiPage{}).Where(
						"id=?",
						page.ID,
					).Update(
						"last_edit_source",
						"",
					).Error,
				)
			}
			spy := &retainedWikiChunkSpy{}
			h.svc.(*wikiPageService).chunkRepo = spy
			// A supplied pipeline edit-source label is not cleanup authority.
			err = h.svc.DeletePage(types.WithWikiEditSource(ctx, types.WikiEditSourcePipeline), kb, page.Slug)
			require.ErrorIs(t, err, repository.ErrWikiAuthoredContentRetained)
			require.Zero(t, spy.deletes)
			var retained types.WikiPage
			require.NoError(t, db.First(&retained, "id=?", page.ID).Error)
			require.Equal(t, "ORIGINAL_MANUAL_V2 [[concept/neighbor]]", retained.Content)
			require.False(t, retained.DeletedAt.Valid)
			var revision types.WikiPageRevision
			require.NoError(t, db.First(&revision, "page_id=? AND version=1", page.ID).Error)
			require.Equal(t, "ORIGINAL_MANUAL_V1 [[concept/neighbor]]", revision.Content)
			var retainedNeighbor types.WikiPage
			require.NoError(t, db.First(&retainedNeighbor, "id=?", neighbor.ID).Error)
			require.Contains(t, retainedNeighbor.InLinks, page.Slug, "rejection must precede backlink mutation")
			// Applicable generic cleanup and even a caller-supplied pruning list
			// cannot turn authored evidence into disposable generated snapshots.
			repo := repository.NewWikiPageRepository(db)
			require.NoError(
				t,
				repo.PruneRevisions(
					ctx,
					types.WikiRevisionPruneRequest{
						PageID:              page.ID,
						KeepFromVersion:     99,
						HardKeepFromVersion: 99,
						PrunableSources: []string{
							initialOrigin,
						},
					},
				),
			)
			require.NoError(t, repo.DeleteRevisionsByPage(ctx, page.ID))
			require.NoError(t, repo.DeleteRevisionsByKnowledgeBaseID(ctx, 1, kb))
			require.NoError(t, db.First(&revision, "page_id=? AND version=1", page.ID).Error)
			require.Equal(t, "ORIGINAL_MANUAL_V1 [[concept/neighbor]]", revision.Content)
		})
	}
}
