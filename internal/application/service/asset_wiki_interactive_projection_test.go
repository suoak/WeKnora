package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Same fixture uses real migrations on native PostgreSQL, not a fake repository.
func TestWikiAssetInteractiveProjectionRetainsSealAndHealthyEndpoints(t *testing.T) {
	db, svc, old := wikiPublishedSourceRefreshFixture(t, true, func(page *types.WikiPage) {
		page.InLinks = types.StringArray{"concept/private-a", "concept/healthy-b"}
	})
	db, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := repository.NewWikiPageRepository(db)
	svc.wikiService.(*wikiPageService).repo = repo
	svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
	svc.chunkRepo = repository.NewChunkRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	seed, err := svc.personalWikiProofContext(ctx, "public-two", "public-two-doc", "other-current")
	require.NoError(t, err)
	for _, source := range []string{"public-two-doc", "other-current"} {
		slug, body := "concept/private-a", "PRIVATE_A_BODY"
		if source == "other-current" {
			slug, body = "concept/healthy-b", "B_ONLY"
		}
		trace, _ := repository.StartWikiInputTrace(seed, source)
		endpoint := &types.WikiPage{
			ID: slug, TenantID: 1, KnowledgeBaseID: "public-two", Slug: slug, Title: body, Content: body,
			PageType: "concept", Status: "published", Version: 1, SourceRefs: types.StringArray{source},
		}
		if source == "other-current" {
			endpoint.OutLinks = types.StringArray{old.Slug}
			endpoint.Content += " [[" + old.Slug + "]]"
		}
		require.NoError(t, repo.Create(trace, endpoint))
	}
	var a types.Knowledge
	require.NoError(t, db.First(&a, "id=?", "public-two-doc").Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "projection-trash",
		Items: []recycle.Selection{{ID: a.ID, UpdatedAt: a.UpdatedAt}},
	})
	require.NoError(t, err)
	work, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
	require.NoError(t, err)
	updates := reconcileWikiDerivedRefresh(work, WikiPendingOp{
		KnowledgeID: "other-current", Op: WikiOpIngest, DerivedRefreshOnly: true,
	}, nil)
	model := &derivedRefreshModel{answer: `{"supported":true,"title":"Current B","aliases":[],` +
		`"summary":"Current B","markdown":"# Current B\nVerified facts"}`}
	var result *types.WikiPage
	changed, _, _, err := svc.refreshDerivedWikiPage(work, model, "public-two", old.Slug, updates, 1, nil, &result)
	require.NoError(t, err)
	require.True(t, changed)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := svc.wikiService.(*wikiPageService).VerifiedWikiBrowserReadContext(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), "public-two")
	require.NoError(t, err)
	original, err := repo.GetBySlug(browser, "public-two", old.Slug)
	require.NoError(t, err)
	originalHash := original.DependencyETag()
	var before repository.WikiMCPProvenance
	require.NoError(t, db.First(&before, "page_id=?", old.ID).Error)
	visible, err := svc.wikiService.GetPageBySlug(repository.WithWikiInteractiveRead(browser), "public-two", old.Slug)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"concept/healthy-b"}, visible.InLinks)
	require.NotContains(t, visible.Content, "PRIVATE_A")
	require.Equal(t, types.StringArray{"concept/private-a", "concept/healthy-b"}, original.InLinks)
	require.Equal(t, originalHash, original.DependencyETag())
	stored, err := repo.GetBySlug(browser, "public-two", old.Slug)
	require.NoError(t, err)
	require.Equal(t, originalHash, stored.DependencyETag())
	var after repository.WikiMCPProvenance
	require.NoError(t, db.First(&after, "page_id=?", old.ID).Error)
	require.Equal(t, before, after)
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
	canceled, cancel := context.WithCancel(repository.WithWikiInteractiveRead(browser))
	cancel()
	_, err = svc.wikiService.GetPageBySlug(canceled, "public-two", old.Slug)
	require.ErrorIs(t, err, context.Canceled)
	dependency := errors.New("endpoint database failure")
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("projection_failure", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Model.(*types.WikiPage); ok {
			_ = tx.AddError(errors.Join(types.ErrAssetNotVisible, dependency))
		}
	}))
	attached := true
	remove := func() {
		if attached {
			require.NoError(t, db.Callback().Row().Remove("projection_failure"))
			attached = false
		}
	}
	t.Cleanup(remove)
	_, err = svc.wikiService.GetPageBySlug(repository.WithWikiInteractiveRead(browser), "public-two", old.Slug)
	require.ErrorIs(t, err, dependency)
	remove()
	require.NoError(t, db.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id=?", "other-current").Error)
	_, err = repository.ProjectWikiInteractivePages(
		repository.WithWikiInteractiveRead(browser), repo, []*types.WikiPage{original},
	)
	require.Error(t, err, "current B revocation after selection cannot return captured B content")
}
