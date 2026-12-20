package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	wikiAssetWebSiblingID      = "asset-web-sibling"
	wikiAssetWebHiddenID       = "asset-web-hidden-proof"
	wikiAssetWebLifecycleID    = "asset-web-lifecycle-page"
	wikiAssetWebHiddenDocID    = "asset-web-hidden-doc"
	wikiAssetWebSharedToken    = "assetwebcommontoken"
	wikiAssetWebSiblingToken   = "assetwebsiblingbody"
	wikiAssetWebHiddenToken    = "assetwebhiddenleak"
	wikiAssetWebLifecycleToken = "assetweblifecycleleak"
)

type wikiAssetWebMembers struct {
	interfaces.TenantMemberRepository
}

func (r wikiAssetWebMembers) GetMembership(
	ctx context.Context,
	user string,
	tenant uint64,
) (*types.TenantMember, error) {
	return r.Get(ctx, user, tenant)
}

type wikiAssetWebKBLookup struct {
	interfaces.KnowledgeBaseRepository
}

func (r wikiAssetWebKBLookup) GetKnowledgeBaseByIDOnly(
	ctx context.Context,
	id string,
) (*types.KnowledgeBase, error) {
	return r.GetKnowledgeBaseByID(ctx, id)
}

// An explicit selected-document grant. This test policy never returns
// inherit, empty IDs, or an all-allow wildcard.
type wikiAssetWebPolicy struct {
	selection access.WebDocumentSelection
}

func (*wikiAssetWebPolicy) CheckKnowledgeBaseRead(
	context.Context,
	types.Caller,
	*types.KnowledgeBase,
) error {
	return nil
}

func (p *wikiAssetWebPolicy) ResolveDocuments(
	context.Context,
	types.Caller,
	*types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	selection := p.selection
	selection.IDs = append([]string(nil), selection.IDs...)
	return selection, nil
}

func wikiAssetWebFixture(
	t *testing.T,
) (*gorm.DB, interfaces.WikiPageRepository, *repository.PersonalWikiStore) {
	t.Helper()
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_ACTIVE_FILE", "")
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	db = types.EnableLegacyReadGuards(db)
	return db, repository.NewWikiPageRepository(db), &repository.PersonalWikiStore{DB: db}
}

func wikiAssetWebStrictScope(
	t *testing.T,
	db *gorm.DB,
	policy *wikiAssetWebPolicy,
) (context.Context, *access.WebKnowledgeReadScope) {
	t.Helper()
	ctx := fixture.Web("A", 1)
	users := repository.NewUserRepository(db)
	members := repository.NewTenantMemberRepository(db)
	tenants := repository.NewTenantRepository(db)
	resolver := access.NewWebWorkspaceAccessResolver(
		users, wikiAssetWebMembers{TenantMemberRepository: members}, tenants,
	)
	workspace, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeCurrentWorkspace,
	})
	require.NoError(t, err)
	ctx, err = workspace.Context(ctx)
	require.NoError(t, err)
	kbs := repository.NewKnowledgeBaseRepository(db)
	kb, err := kbs.GetKnowledgeBaseByID(ctx, "public-two")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(
		ctx,
		workspace,
		[]*types.KnowledgeBase{kb},
		wikiAssetWebKBLookup{KnowledgeBaseRepository: kbs},
		policy,
		repository.NewKnowledgeRepository(db),
	)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	fromContext, strict, err := access.WebKnowledgeReadScopeFromContext(ctx)
	require.NoError(t, err)
	require.True(t, strict)
	require.Same(t, scope, fromContext)
	return ctx, scope
}

func wikiAssetWebAuthorized(
	ctx context.Context,
	t *testing.T,
	scope *access.WebKnowledgeReadScope,
) []string {
	t.Helper()
	selection, err := scope.Documents(ctx, "public-two", 1)
	require.NoError(t, err)
	require.Equal(t, access.WebDocumentsSelected, selection.Mode)
	require.NotEmpty(t, selection.IDs)
	return selection.IDs
}

func wikiAssetWebPageIDs(pages []*types.WikiPage) []string {
	ids := make([]string, len(pages))
	for i, page := range pages {
		ids[i] = page.ID
	}
	return ids
}

func wikiAssetWebCreatePage(
	ctx context.Context,
	t *testing.T,
	repo interfaces.WikiPageRepository,
	id string,
	content string,
	refs ...string,
) *types.WikiPage {
	t.Helper()
	page := &types.WikiPage{
		ID:              id,
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/" + id,
		Title:           id,
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         content,
		Version:         1,
		SourceRefs:      types.StringArray(refs),
	}
	require.NoError(t, repo.Create(ctx, page))
	return page
}

func wikiAssetWebSealSources(t *testing.T, db *gorm.DB, pageID string) map[string]string {
	t.Helper()
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", pageID).Take(&seal).Error)
	var sources map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &sources))
	return sources
}

func wikiAssetWebStoredContent(t *testing.T, db *gorm.DB, pageID string) string {
	t.Helper()
	var stored struct{ Content string }
	require.NoError(t, db.Raw("SELECT content FROM wiki_pages WHERE id=?", pageID).Scan(&stored).Error)
	return stored.Content
}

func TestWikiAssetWebStrictScopeSealHidesNarrowVisibleSourceRefs(t *testing.T) {
	db, repo, store := wikiAssetWebFixture(t)
	gen1, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	sibling := wikiAssetWebCreatePage(gen1, t, repo, wikiAssetWebSiblingID,
		wikiAssetWebSharedToken+" "+wikiAssetWebSiblingToken, "public-two-doc")

	// Complete one generation while both documents are eligible. The page's
	// visible SourceRefs remain narrow, but its persisted seal covers the full
	// generation source closure (no traced refresh replacement is active).
	addWikiSelectionDocument(t, db, wikiAssetWebHiddenDocID, "web", "completed", "enabled")
	gen2, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	require.True(t, selection.Eligible[wikiAssetWebHiddenDocID])
	hiddenContent := wikiAssetWebSharedToken + " " + wikiAssetWebHiddenToken
	hidden := wikiAssetWebCreatePage(gen2, t, repo, wikiAssetWebHiddenID,
		hiddenContent, "public-two-doc")
	require.Equal(t, types.StringArray{"public-two-doc"}, hidden.SourceRefs)
	hiddenSeal := wikiAssetWebSealSources(t, db, hidden.ID)
	require.Len(t, hiddenSeal, 2)
	require.Contains(t, hiddenSeal, "public-two-doc")
	require.Contains(t, hiddenSeal, wikiAssetWebHiddenDocID)

	policy := &wikiAssetWebPolicy{selection: access.WebDocumentSelection{
		Mode: access.WebDocumentsSelected, IDs: []string{"public-two-doc"},
	}}
	ctx, scope := wikiAssetWebStrictScope(t, db, policy)
	authorized := wikiAssetWebAuthorized(ctx, t, scope)
	require.Equal(t, []string{"public-two-doc"}, authorized)

	pages, partial, err := store.VerifiedPages(ctx, 1, "public-two", authorized)
	require.NoError(t, err)
	require.False(t, partial, "count and body prefilters must exclude the hidden page together")
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(pages))
	require.Contains(t, pages[0].Content, wikiAssetWebSiblingToken)
	require.NotContains(t, pages[0].Content, wikiAssetWebHiddenToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", authorized, pages))

	bySlug, partial, err := store.VerifiedPagesWindow(
		ctx, 1, "public-two", authorized, hidden.Slug, 1,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, bySlug)

	hiddenSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", authorized, wikiAssetWebHiddenToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, hiddenSearch)

	sharedSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", authorized, wikiAssetWebSharedToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(sharedSearch))
	require.NotContains(t, sharedSearch[0].Content, wikiAssetWebHiddenToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", authorized, sharedSearch))
	require.Equal(t, hiddenContent, wikiAssetWebStoredContent(t, db, hidden.ID),
		"the denied page retains its original persisted evidence")
}

func TestWikiAssetWebLostLifecycleVisibilityKeepsSiblingReadable(t *testing.T) {
	db, repo, store := wikiAssetWebFixture(t)
	gen1, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	sibling := wikiAssetWebCreatePage(gen1, t, repo, wikiAssetWebSiblingID,
		wikiAssetWebSharedToken+" "+wikiAssetWebSiblingToken, "public-two-doc")

	addWikiSelectionDocument(t, db, wikiAssetWebHiddenDocID, "web", "completed", "enabled")
	gen2, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	require.True(t, selection.Eligible[wikiAssetWebHiddenDocID])
	affectedContent := wikiAssetWebSharedToken + " " + wikiAssetWebLifecycleToken
	affected := wikiAssetWebCreatePage(gen2, t, repo, wikiAssetWebLifecycleID,
		affectedContent, "public-two-doc", wikiAssetWebHiddenDocID)
	require.Len(t, wikiAssetWebSealSources(t, db, affected.ID), 2)

	policy := &wikiAssetWebPolicy{selection: access.WebDocumentSelection{
		Mode: access.WebDocumentsSelected,
		IDs:  []string{"public-two-doc", wikiAssetWebHiddenDocID},
	}}
	ctx, scope := wikiAssetWebStrictScope(t, db, policy)
	authorized := wikiAssetWebAuthorized(ctx, t, scope)
	require.ElementsMatch(t, []string{"public-two-doc", wikiAssetWebHiddenDocID}, authorized)

	before, partial, err := store.VerifiedPages(ctx, 1, "public-two", authorized)
	require.NoError(t, err)
	require.False(t, partial)
	require.ElementsMatch(t, []string{sibling.ID, affected.ID}, wikiAssetWebPageIDs(before))

	// The synthetic lifecycle row models a source visibility loss without
	// rewriting or deleting the original page/source evidence.
	require.NoError(t, db.Exec(
		"INSERT INTO knowledge_asset_lifecycles "+
			"(tenant_id,knowledge_id,state,version,updated_at) VALUES (?,?,?,?,?)",
		1, wikiAssetWebHiddenDocID, "trashed", 1, time.Now().UTC(),
	).Error)
	require.ElementsMatch(t, []string{"public-two-doc", wikiAssetWebHiddenDocID},
		wikiAssetWebAuthorized(ctx, t, scope),
		"the document policy still grants both IDs; lifecycle visibility must do the suppression")

	pages, partial, err := store.VerifiedPages(ctx, 1, "public-two", authorized)
	require.NoError(t, err)
	require.False(t, partial, "lifecycle alias predicates must match the count and body queries")
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(pages))
	require.Contains(t, pages[0].Content, wikiAssetWebSiblingToken)
	require.NotContains(t, pages[0].Content, wikiAssetWebLifecycleToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", authorized, pages))

	bySlug, partial, err := store.VerifiedPagesWindow(
		ctx, 1, "public-two", authorized, affected.Slug, 1,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, bySlug)

	affectedSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", authorized, wikiAssetWebLifecycleToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, affectedSearch)

	sharedSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", authorized, wikiAssetWebSharedToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(sharedSearch))
	require.NotContains(t, sharedSearch[0].Content, wikiAssetWebLifecycleToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", authorized, sharedSearch))
	require.Equal(t, affectedContent, wikiAssetWebStoredContent(t, db, affected.ID),
		"lifecycle suppression preserves the original page evidence")
}

func TestWikiAssetWebLostSourceAuthorizationKeepsSiblingReadable(t *testing.T) {
	db, repo, store := wikiAssetWebFixture(t)
	gen1, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	sibling := wikiAssetWebCreatePage(gen1, t, repo, wikiAssetWebSiblingID,
		wikiAssetWebSharedToken+" "+wikiAssetWebSiblingToken, "public-two-doc")

	addWikiSelectionDocument(t, db, wikiAssetWebHiddenDocID, "web", "completed", "enabled")
	gen2, selection, err := repository.BeginWikiDocumentGeneration(context.Background(), repo, "public-two")
	require.NoError(t, err)
	require.True(t, selection.Eligible["public-two-doc"])
	require.True(t, selection.Eligible[wikiAssetWebHiddenDocID])
	hiddenContent := wikiAssetWebSharedToken + " " + wikiAssetWebHiddenToken
	hidden := wikiAssetWebCreatePage(gen2, t, repo, wikiAssetWebHiddenID,
		hiddenContent, "public-two-doc")
	require.Equal(t, types.StringArray{"public-two-doc"}, hidden.SourceRefs)
	hiddenSeal := wikiAssetWebSealSources(t, db, hidden.ID)
	require.Len(t, hiddenSeal, 2)
	require.Contains(t, hiddenSeal, "public-two-doc")
	require.Contains(t, hiddenSeal, wikiAssetWebHiddenDocID)

	policy := &wikiAssetWebPolicy{selection: access.WebDocumentSelection{
		Mode: access.WebDocumentsSelected,
		IDs:  []string{"public-two-doc", wikiAssetWebHiddenDocID},
	}}
	ctx, scope := wikiAssetWebStrictScope(t, db, policy)
	authorized := wikiAssetWebAuthorized(ctx, t, scope)
	require.ElementsMatch(t, []string{"public-two-doc", wikiAssetWebHiddenDocID}, authorized)
	before, partial, err := store.VerifiedPages(ctx, 1, "public-two", authorized)
	require.NoError(t, err)
	require.False(t, partial)
	require.ElementsMatch(t, []string{sibling.ID, hidden.ID}, wikiAssetWebPageIDs(before))
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", authorized, before))

	// Narrow the live policy within the same strict scope. The existing scope
	// intersects its original order with the current grant, so IDs become A only.
	policy.selection = access.WebDocumentSelection{
		Mode: access.WebDocumentsSelected, IDs: []string{"public-two-doc"},
	}
	narrowed := wikiAssetWebAuthorized(ctx, t, scope)
	require.Equal(t, []string{"public-two-doc"}, narrowed)

	pages, partial, err := store.VerifiedPages(ctx, 1, "public-two", narrowed)
	require.NoError(t, err)
	require.False(t, partial, "narrowed full-proof prefilters must match count and body queries")
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(pages))
	require.NotContains(t, pages[0].Content, wikiAssetWebHiddenToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", narrowed, pages))

	bySlug, partial, err := store.VerifiedPagesWindow(
		ctx, 1, "public-two", narrowed, hidden.Slug, 1,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, bySlug)

	hiddenSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", narrowed, wikiAssetWebHiddenToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.Empty(t, hiddenSearch)

	sharedSearch, partial, err := store.VerifiedSearchPages(
		ctx, 1, "public-two", narrowed, wikiAssetWebSharedToken,
	)
	require.NoError(t, err)
	require.False(t, partial)
	require.ElementsMatch(t, []string{sibling.ID}, wikiAssetWebPageIDs(sharedSearch))
	require.NotContains(t, sharedSearch[0].Content, wikiAssetWebHiddenToken)
	require.NoError(t, store.RevalidatePages(ctx, 1, "public-two", narrowed, sharedSearch))
	require.Equal(t, hiddenContent, wikiAssetWebStoredContent(t, db, hidden.ID),
		"source authorization loss does not erase the original page evidence")
}
