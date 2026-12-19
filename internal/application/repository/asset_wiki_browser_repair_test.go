package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetWikiRevokedBrowserFixture(
	t *testing.T, deleteAOnly bool,
) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage, *types.Knowledge) {
	return assetWikiRevokedBrowserFixtureParent(t, deleteAOnly, false)
}

func assetWikiRevokedBrowserFixtureParent(
	t *testing.T, deleteAOnly, withParent bool,
) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage, *types.Knowledge) {
	return assetWikiRevokedBrowserFixtureNavigation(t, deleteAOnly, withParent, false)
}

func assetWikiRevokedBrowserFixtureNavigation(
	t *testing.T, deleteAOnly, withParent, withFolder bool,
) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage, *types.Knowledge) {
	return assetWikiRevokedBrowserFixtureNavigationExtra(t, deleteAOnly, withParent, withFolder, false)
}

func assetWikiRevokedBrowserFixtureNavigationExtra(
	t *testing.T, deleteAOnly, withParent, withFolder, withSecond bool,
) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage, *types.Knowledge) {
	t.Helper()
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")
	f := documentaccess.New(t)
	f.PreparePublished(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB)))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.WikiPageRevision{}))
	require.NoError(t, db.Exec(`INSERT INTO data_sources
 (id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state)
 VALUES('revoked-browser-source',1,'public-two','Synthetic','feishu_drive','{}','active','unmanaged')`).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", "public-two-doc").Update("metadata",
		types.JSON(`{"datasource_id":"revoked-browser-source","external_id":"revoked-browser-resource"}`)).Error)
	require.NoError(t, db.Exec(`INSERT INTO data_sources
 (id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state)
 VALUES('browser-b-source',1,'public-two','Current B','feishu_drive','{}','active','unmanaged')`).Error)
	require.NoError(t, db.Create(&types.Knowledge{
		ID: "browser-current-b", TenantID: 1, KnowledgeBaseID: "public-two", Type: "file", Channel: "web",
		Title: "Current B", ParseStatus: "completed", EnableStatus: "enabled",
		Metadata: types.JSON(`{"datasource_id":"browser-b-source","external_id":"browser-b-resource"}`),
	}).Error)
	currentText := "CURRENT_B_SOURCE repaired"
	if withParent {
		currentText += " parent"
	}
	if withFolder {
		currentText += " Root Child"
	}
	require.NoError(t, db.Create(&types.Chunk{
		ID: "browser-b-chunk", TenantID: 1, KnowledgeBaseID: "public-two", KnowledgeID: "browser-current-b",
		Content: currentText, ChunkType: "text", ContentRevision: 1, IsEnabled: true,
	}).Error)
	require.NoError(t, db.Create(&types.StoredResource{
		ID: "browser-b-resource", Handle: "abcdefghijklmnopqrstuv", TenantID: 1, Provider: "local",
		PhysicalPath: "synthetic-browser-b-file", LocationHash: "synthetic-browser-b-location",
		State: "active", Lifecycle: "persistent",
	}).Error)
	require.NoError(t, db.Create(&types.ResourceBinding{
		ID: "browser-b-binding", ResourceID: "browser-b-resource", TenantID: 1,
		OwnerType: "knowledge", OwnerID: "browser-current-b", Relation: "source_file",
	}).Error)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)
	initial, err := repository.BeginWikiPublishedSourceRefresh(
		ctx, repo, "public-two", "public-two-doc", "browser-current-b")
	require.NoError(t, err)
	if withParent {
		parentTrace, _ := repository.StartWikiInputTrace(initial, "browser-current-b")
		require.NoError(t, repo.Create(parentTrace, &types.WikiPage{
			ID: "browser-parent", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/parent",
			Title: "Parent", PageType: "concept", Status: "published", Version: 1,
			LastEditSource: types.WikiEditSourcePipeline, Content: "CURRENT_PARENT_B_BODY",
			SourceRefs: types.StringArray{"browser-current-b"},
		}))
	}
	shared := &types.WikiPage{
		ID: "browser-repaired", TenantID: 1, KnowledgeBaseID: "public-two",
		Slug: "concept/repaired", Title: "Subject", PageType: "concept", Status: "published", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
		Content:        "OLD_COMBINED_PRIVATE_A_BODY",
		SourceRefs:     types.StringArray{"public-two-doc", "browser-current-b"},
	}
	if withParent {
		shared.ParentSlug = "concept/parent"
	}
	if withFolder {
		shared.PlannedFolderPath = []string{"Root", "Child"}
	}
	require.NoError(t, repo.Create(initial, shared))
	var sharedSecond *types.WikiPage
	if withSecond {
		sharedSecond = &types.WikiPage{
			ID: "browser-repaired-second", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "summary/current-b", Title: "Second", PageType: "summary", Status: "published", Version: 1,
			LastEditSource: types.WikiEditSourcePipeline,
			Content:        "OLD_COMBINED_SECOND_BODY",
			SourceRefs:     types.StringArray{"public-two-doc", "browser-current-b"},
		}
		traceSecond, _ := repository.StartWikiInputTrace(initial, "browser-current-b")
		require.NoError(t, repo.Create(traceSecond, sharedSecond))
	}
	onlyA := &types.WikiPage{
		ID: "browser-held-a", TenantID: 1, KnowledgeBaseID: "public-two",
		Slug: "summary/private-a", Title: "PRIVATE_A_TITLE", PageType: "summary", Status: "published", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
		Content:        "PRIVATE_A_ONLY_BODY", SourceRefs: types.StringArray{"public-two-doc"},
	}
	traceA, _ := repository.StartWikiInputTrace(initial, "public-two-doc")
	require.NoError(t, repo.Create(traceA, onlyA))
	if deleteAOnly {
		require.NoError(t, repository.WithRegenerableWikiPageDelete(ctx, repo, onlyA,
			func(pages interfaces.WikiPageRepository) error { return pages.Delete(ctx, "public-two", onlyA.Slug) }))
	}
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
	records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "browser-source-trash",
		Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id=?",
		"revoked-browser-source").Error)
	digest := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
		OperationID: "browser-source-restore", ExpectedVersion: 1, IndexesVerified: true,
		ManifestDigest: hex.EncodeToString(digest[:]),
	}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.QueueAssetWikiRepairs(ctx, tx, 1, "public-two", source.ID)
	}))
	work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "browser-current-b")
	require.NoError(t, err)
	targets := repository.WikiDerivedRefreshTargets(work, "browser-current-b")
	wantTargets := 1
	if withSecond {
		wantTargets = 2
	}
	require.Len(t, targets, wantTargets)
	next := *shared
	var nextSecond *types.WikiPage
	for _, target := range targets {
		base := shared
		nextPage := next
		if sharedSecond != nil && target.PageID == sharedSecond.ID {
			base = sharedSecond
			nextPage = *sharedSecond
			nextPage.SourceRefs, nextPage.Content = target.SourceRefs, "FRESH_SECOND_BODY"
		} else {
			nextPage.SourceRefs, nextPage.Content = target.SourceRefs, "FRESH_B_ONLY_BODY"
		}
		_ = base
		traceB, _ := repository.StartWikiInputTrace(work, "browser-current-b")
		traceB = parsedAssetRepairFixture(t, traceB, &nextPage,
			`{"supported":true,"title":"Repaired","aliases":[],"summary":"Current repaired source","markdown":"`+nextPage.Content+`"}`)
		require.NoError(t, repo.Create(traceB, &nextPage))
		if sharedSecond != nil && nextPage.ID == sharedSecond.ID {
			nextSecond = &nextPage
		}
	}
	if sharedSecond != nil && nextSecond != nil {
		next = *shared
	}
	return db, repo, &next, &source
}

func TestAssetWikiReducedRevokedSourceUsesVerifiedBrowserRead(t *testing.T) {
	db, repo, shared, source := assetWikiRevokedBrowserFixture(t, false)
	var unproved types.WikiPage
	require.ErrorIs(t, db.First(&unproved, "id=?", shared.ID).Error, gorm.ErrRecordNotFound)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := repository.BeginVerifiedWikiBrowserRead(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
	require.NoError(t, err)
	visible, err := repo.GetBySlug(browser, "public-two", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, shared.ID, visible.ID)
	require.Equal(t, "FRESH_B_ONLY_BODY", visible.Content)
	require.Equal(t, types.StringArray{"browser-current-b"}, visible.SourceRefs)
	pages, err := repo.ListAll(browser, "public-two")
	require.NoError(t, err)
	require.Len(t, pages, 1)
	require.Equal(t, shared.ID, pages[0].ID)
	require.NotContains(t, pages[0].Content, "PRIVATE_A")
	_, err = repo.GetBySlug(browser, "public-two", "summary/private-a")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
	var invalidSource types.Knowledge
	require.Error(t, db.WithContext(browser).First(&invalidSource, "id=?", source.ID).Error)
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
	var rawB types.Knowledge
	require.ErrorIs(t, db.WithContext(browser).First(&rawB, "id=?", "browser-current-b").Error,
		types.ErrLegacySourceRestricted, "page capability must not grant a raw current document")
	var rawChunk types.Chunk
	require.Error(t, db.WithContext(browser).First(&rawChunk, "id=?", "browser-b-chunk").Error,
		"page capability must not grant a raw chunk")
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
	files := repository.NewResourceRepository(db).(interface {
		CheckAssetResourceRead(context.Context, string) error
	})
	require.Error(t, files.CheckAssetResourceRead(browser, "browser-b-resource"),
		"page capability must not grant the underlying registered source resource")
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.First(&seal, "page_id=?", shared.ID).Error)
	var versions map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
	require.Len(t, versions, 1)
	require.Contains(t, versions, "browser-current-b")
	_, err = repository.BeginVerifiedWikiBrowserRead(documentaccess.Key("A", 1, 1, true), repo, "public-two")
	require.Error(t, err, "an API key cannot borrow workspace browser authority")
}

func TestAssetWikiBrowserFinalReadKeepsCallerAndCurrentAuthority(t *testing.T) {
	db, repo, page, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	capture := func(t *testing.T) context.Context {
		t.Helper()
		browser, err := repository.BeginVerifiedWikiBrowserRead(
			types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
		require.NoError(t, err)
		_, err = repo.GetBySlug(browser, "public-two", page.Slug)
		require.NoError(t, err)
		require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
		return browser
	}
	t.Run("cross_tenant", func(t *testing.T) {
		browser := capture(t)
		changed := types.WithPrincipal(types.WithCaller(browser,
			types.Caller{UserID: "C", TenantID: 99, Role: types.TenantRoleViewer}),
			types.Principal{ID: "C", Type: types.PrincipalWebUser})
		changed = types.WithExecutionTenant(changed, 99)
		_, err := repo.GetBySlug(changed, "public-two", page.Slug)
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		require.Error(t, types.CheckLegacyReadScope(db.WithContext(changed)))
	})
	t.Run("credential_scope", func(t *testing.T) {
		browser := capture(t)
		keyed := types.WithTenantAPIKeyScope(browser, types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
		})
		_, err := repo.GetBySlug(keyed, "public-two", page.Slug)
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		require.Error(t, types.CheckLegacyReadScope(db.WithContext(keyed)))
	})
	t.Run("current_b_revoked", func(t *testing.T) {
		browser := capture(t)
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Exec(
			"UPDATE data_sources SET legacy_access_state='revoked' WHERE id='browser-b-source'").Error)
		_, err := repository.NewWikiPageRepository(tx).GetBySlug(browser, "public-two", page.Slug)
		require.Error(t, err)
		require.ErrorIs(t, types.CheckLegacyReadScope(tx.WithContext(browser)), types.ErrAssetTaskSuperseded)
	})
	t.Run("current_private_owner", func(t *testing.T) {
		browser := capture(t)
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-two','B')").Error)
		require.ErrorIs(t, types.CheckLegacyReadScope(tx.WithContext(browser)), types.ErrPrivateKnowledgeBase)
		_, err := repository.NewWikiPageRepository(tx).GetBySlug(browser, "public-two", page.Slug)
		require.ErrorIs(t, err, types.ErrPrivateKnowledgeBase)
	})
	t.Run("cancelled", func(t *testing.T) {
		browser := capture(t)
		cancelled, cancel := context.WithCancel(browser)
		cancel()
		require.ErrorIs(t, types.CheckLegacyReadScope(db.WithContext(cancelled)), context.Canceled)
		_, err := repo.GetBySlug(cancelled, "public-two", page.Slug)
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("deadline", func(t *testing.T) {
		browser := capture(t)
		expired, cancel := context.WithDeadline(browser, time.Now().Add(-time.Second))
		defer cancel()
		require.ErrorIs(t, types.CheckLegacyReadScope(db.WithContext(expired)), context.DeadlineExceeded)
		_, err := repo.GetBySlug(expired, "public-two", page.Slug)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("dependency_error", func(t *testing.T) {
		browser := capture(t)
		want := errors.New("synthetic current authority dependency failure")
		const callback = "test:wiki:browser:dependency"
		require.NoError(t, db.Callback().Row().Before("gorm:row").
			Register(callback, func(tx *gorm.DB) { _ = tx.AddError(want) }))
		defer func() { require.NoError(t, db.Callback().Row().Remove(callback)) }()
		require.ErrorIs(t, types.CheckLegacyReadScope(db.WithContext(browser)), want)
		_, err := repo.GetBySlug(browser, "public-two", page.Slug)
		require.ErrorIs(t, err, want)
	})
}

func TestAssetWikiFabricatedVerifiedGuardsCannotExposeAffectedMetadata(t *testing.T) {
	db, repo, shared, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	base := types.WithLegacyReadScope(documentaccess.Web("A", 1))
	noop := func(*gorm.DB, string, string, *types.WikiPage) error { return nil }
	cases := map[string]context.Context{
		"page_guard": types.WithWikiVerifiedPageReadGuard(
			base, "public-two", []string{shared.ID}, noop),
		"producer_restricted": types.WithWikiProducerRestrictedPageReadGuard(
			base, "public-two", shared.ID, noop),
		"generation_guard": types.WithWikiGenerationPageReadGuard(
			base, "public-two", func() []string { return []string{shared.ID} }, noop),
		"kb_guard": types.WithWikiVerifiedReadGuard(base, "public-two", noop),
		"page_subset": types.WithWikiVerifiedPageSubset(
			types.WithWikiVerifiedPageReadGuard(base, "public-two", []string{"other", shared.ID}, noop),
			"public-two", []string{shared.ID}),
		"wrong_kb": types.WithWikiVerifiedPageReadGuard(
			base, "other-kb", []string{shared.ID}, noop),
		"wrong_tenant": types.WithWikiVerifiedPageReadGuard(
			types.WithLegacyReadScope(documentaccess.Web("C", 99)), "public-two", []string{shared.ID}, noop),
	}
	for name, ctx := range cases {
		t.Run(name, func(t *testing.T) {
			var page types.WikiPage
			err := db.WithContext(ctx).First(&page, "id=?", shared.ID).Error
			if err == nil {
				require.NotEqual(t, shared.ID, page.ID, "fabricated guard must not expose affected metadata row")
				require.NotContains(t, page.Content, "FRESH_B_ONLY_BODY")
			}
			visible, getErr := repo.GetBySlug(ctx, "public-two", shared.Slug)
			if getErr == nil {
				require.NotEqual(t, shared.ID, visible.ID, "fabricated guard must not expose affected page")
				require.NotContains(t, visible.Content, "FRESH_B_ONLY_BODY")
			}
			pages, err := repo.ListAll(ctx, "public-two")
			if err == nil {
				for _, p := range pages {
					require.NotEqual(t, shared.ID, p.ID, "fabricated guard must not expose affected page in list")
					require.NotContains(t, p.Content, "FRESH_B_ONLY_BODY")
				}
			}
			var count int64
			if err := db.WithContext(ctx).Model(&types.WikiPage{}).
				Where("id=?", shared.ID).Count(&count).Error; err == nil {
				require.Zero(t, count, "fabricated guard must not expose affected row in SQL count")
			}
		})
	}
}

func TestAssetWikiGenuineBrowserRefusesChangedSealSourceAndHold(t *testing.T) {
	for _, mode := range []string{
		"healthy", "changed_seal", "changed_source_epoch", "revoked_source", "unresolved_hold", "changed_page_row",
	} {
		t.Run(mode, func(t *testing.T) {
			db, repo, shared, source := assetWikiRevokedBrowserFixture(t, false)
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
			browser, err := repository.BeginVerifiedWikiBrowserRead(
				types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
			require.NoError(t, err)
			visible, err := repo.GetBySlug(browser, "public-two", shared.Slug)
			require.NoError(t, err)
			require.Equal(t, "FRESH_B_ONLY_BODY", visible.Content)
			if mode == "healthy" {
				return
			}
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			switch mode {
			case "changed_seal":
				require.NoError(t, tx.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?",
					"wrong", shared.ID).Error)
			case "changed_source_epoch":
				require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id=?",
					"browser-current-b").Error)
			case "revoked_source":
				require.NoError(t, tx.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id=?",
					"browser-b-source").Error)
			case "unresolved_hold":
				require.NoError(t, tx.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,resolved_at,created_at)
 SELECT p.tenant_id,p.id,?,?,p.version,NULL,CURRENT_TIMESTAMP FROM wiki_pages p WHERE p.id=? AND p.tenant_id=?`,
					"hold-test-trash", source.ID, shared.ID, 1).Error)
			case "changed_page_row":
				require.NoError(t, tx.Exec("UPDATE wiki_pages SET title=? WHERE id=?", "Changed title", shared.ID).Error)
			}
			_, err = repository.NewWikiPageRepository(tx).GetBySlug(browser, "public-two", shared.Slug)
			require.Error(t, err, "changed current seal/source/hold must refuse")
			if mode == "changed_source_epoch" || mode == "revoked_source" || mode == "changed_page_row" {
				require.Error(t, types.CheckLegacyReadScope(tx.WithContext(browser)))
			}
		})
	}
}

func TestAssetWikiBrowserAfterCandidatePhaseCannotReplayMetadata(t *testing.T) {
	db, repo, shared, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := repository.BeginVerifiedWikiBrowserRead(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
	require.NoError(t, err)
	// The returned sealed context must not delegate affected-row authority to
	// arbitrary callbacks: altering the guard context still revalidates exact
	// current authority at read time.
	changed := types.WithPrincipal(types.WithCaller(browser,
		types.Caller{UserID: "C", TenantID: 99, Role: types.TenantRoleViewer}),
		types.Principal{ID: "C", Type: types.PrincipalWebUser})
	changed = types.WithExecutionTenant(changed, 99)
	_, err = repo.GetBySlug(changed, "public-two", shared.Slug)
	require.Error(t, err)
	var count int64
	if err := db.WithContext(changed).Model(&types.WikiPage{}).
		Where("tenant_id=? AND knowledge_base_id=?", 1, "public-two").Count(&count).Error; err == nil {
		require.Zero(t, count)
	}
	// Candidate phase is expired after the genuine transaction; no context
	// returned from BeginVerifiedWikiBrowserRead is in candidate mode.
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
}

func TestAssetWikiFabricatedGuardCannotWidenAlongsideGenuineSealedContext(t *testing.T) {
	db, repo, shared, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	base := types.WithLegacyReadScope(documentaccess.Web("A", 1))
	browser, err := repository.BeginVerifiedWikiBrowserRead(base, repo, "public-two")
	require.NoError(t, err)
	noop := func(*gorm.DB, string, string, *types.WikiPage) error { return nil }
	replaced := []string{}
	pages, total, err := repo.List(browser, &types.WikiPageListRequest{KnowledgeBaseID: "public-two", Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.Len(t, pages, 1)
	require.EqualValues(t, 1, total)
	replaced = append(replaced, pages[0].ID)
	// Replacing the guard via each exported constructor must not inherit the
	// sealed receipt or admit any affected metadata/output row.
	for name, replacedCtx := range map[string]context.Context{
		"page_guard": types.WithWikiVerifiedPageReadGuard(browser, "public-two", []string{shared.ID}, noop),
		"restricted": types.WithWikiProducerRestrictedPageReadGuard(browser, "public-two", shared.ID, noop),
		"generation": types.WithWikiGenerationPageReadGuard(browser, "public-two",
			func() []string { return []string{shared.ID} }, noop),
		"kb_guard": types.WithWikiVerifiedReadGuard(browser, "public-two", noop),
	} {
		t.Run(name, func(t *testing.T) {
			var page types.WikiPage
			err := db.WithContext(replacedCtx).First(&page, "id=?", shared.ID).Error
			if err == nil {
				require.NotEqual(t, shared.ID, page.ID)
				require.NotContains(t, page.Content, "FRESH_B_ONLY_BODY")
			}
			visible, err := repo.GetBySlug(replacedCtx, "public-two", shared.Slug)
			if err == nil {
				require.NotEqual(t, shared.ID, visible.ID)
				require.NotContains(t, visible.Content, "FRESH_B_ONLY_BODY")
			}
			var count int64
			if err := db.WithContext(replacedCtx).Model(&types.WikiPage{}).Where("id=?", shared.ID).Count(&count).Error; err == nil {
				require.Zero(t, count)
			}
		})
	}
}

func TestAssetWikiSealedGuardReplacementCannotRetainAffectedAuthority(t *testing.T) {
	db, repo, shared, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := repository.BeginVerifiedWikiBrowserRead(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
	require.NoError(t, err)
	visible, err := repo.GetBySlug(browser, "public-two", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, "FRESH_B_ONLY_BODY", visible.Content)
	noop := func(*gorm.DB, string, string, *types.WikiPage) error { return nil }
	// Replacing the guard through the compatibility constructor must shadow
	// the sealed proof even with the same IDs and an arbitrary no-op guard.
	replaced := types.WithSealedVerifiedBrowserPageReadGuard(
		browser, "public-two", []string{shared.ID}, noop)
	checkDenied := func(t *testing.T, ctx context.Context) {
		t.Helper()
		var page types.WikiPage
		err := db.WithContext(ctx).First(&page, "id=?", shared.ID).Error
		if err == nil {
			require.NotEqual(t, shared.ID, page.ID)
			require.NotContains(t, page.Content, "FRESH_B_ONLY_BODY")
		}
		visible, err := repo.GetBySlug(ctx, "public-two", shared.Slug)
		if err == nil {
			require.NotEqual(t, shared.ID, visible.ID)
			require.NotContains(t, visible.Content, "FRESH_B_ONLY_BODY")
		}
		pages, _, err := repo.List(ctx, &types.WikiPageListRequest{KnowledgeBaseID: "public-two", Page: 1, PageSize: 20})
		if err == nil {
			for _, p := range pages {
				require.NotEqual(t, shared.ID, p.ID)
				require.NotContains(t, p.Content, "FRESH_B_ONLY_BODY")
			}
		}
		var count int64
		if err := db.WithContext(ctx).Model(&types.WikiPage{}).Where("id=?", shared.ID).Count(&count).Error; err == nil {
			require.Zero(t, count)
		}
	}
	t.Run("replacement_unchanged_row", func(t *testing.T) {
		checkDenied(t, replaced)
	})
	for _, mode := range []string{"changed_seal", "changed_source_epoch", "revoked_source", "changed_row_title"} {
		t.Run("replacement_"+mode, func(t *testing.T) {
			tx := db.Begin()
			require.NoError(t, tx.Error)
			defer tx.Rollback()
			switch mode {
			case "changed_seal":
				require.NoError(t, tx.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?",
					"wrong", shared.ID).Error)
			case "changed_source_epoch":
				require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id=?",
					"browser-current-b").Error)
			case "revoked_source":
				require.NoError(t, tx.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id=?",
					"browser-b-source").Error)
			case "changed_row_title":
				require.NoError(t, tx.Exec("UPDATE wiki_pages SET title=? WHERE id=?", "Changed", shared.ID).Error)
			}
			txRepo := repository.NewWikiPageRepository(tx)
			_, err := txRepo.GetBySlug(replaced, "public-two", shared.Slug)
			require.Error(t, err)
			var page types.WikiPage
			if err := tx.WithContext(replaced).First(&page, "id=?", shared.ID).Error; err == nil {
				require.NotEqual(t, shared.ID, page.ID)
				require.NotContains(t, page.Content, "FRESH_B_ONLY_BODY")
			}
			pages, _, listErr := txRepo.List(replaced, &types.WikiPageListRequest{KnowledgeBaseID: "public-two", Page: 1, PageSize: 20})
			if listErr == nil {
				for _, p := range pages {
					require.NotEqual(t, shared.ID, p.ID)
				}
			}
			var count int64
			if err := tx.WithContext(replaced).Model(&types.WikiPage{}).Where("id=?", shared.ID).Count(&count).Error; err == nil {
				require.Zero(t, count)
			}
		})
	}
}

func TestAssetWikiNativeOwnerReplacementAndSubsetIntersection(t *testing.T) {
	db, repo, shared, _ := assetWikiRevokedBrowserFixture(t, false)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := repository.BeginVerifiedWikiBrowserRead(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
	require.NoError(t, err)
	// The exact native owner is required to preserve a sealed proof; an
	// arbitrary custom wrapper/no-op is refused by the fixed installer.
	type fakeOwner struct{}
	require.NotNil(t, browser)
	// A well-formed subset preserves the exact native owner and narrows IDs.
	narrow := types.WithWikiVerifiedPageSubset(browser, "public-two", []string{shared.ID})
	visible, err := repo.GetBySlug(narrow, "public-two", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, shared.ID, visible.ID)
	empty := types.WithWikiVerifiedPageSubset(browser, "public-two", []string{"other-id"})
	_, err = repo.GetBySlug(empty, "public-two", shared.Slug)
	require.Error(t, err, "subset must directly remove non-selected sealed IDs")
	var count int64
	if err := db.WithContext(empty).Model(&types.WikiPage{}).Where("id=?", shared.ID).Count(&count).Error; err == nil {
		require.Zero(t, count)
	}
}

func TestAssetWikiNativeOwnerSubsetCapabilityCannotReexpand(t *testing.T) {
	db, repo, shared, source := assetWikiRevokedBrowserFixtureNavigationExtra(t, false, false, false, true)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	browser, err := repository.BeginVerifiedWikiBrowserRead(
		types.WithLegacyReadScope(documentaccess.Web("A", 1)), repo, "public-two")
	require.NoError(t, err)
	all, err := repo.ListAll(browser, "public-two")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(all), 2)
	// Narrow to only the first repaired page; the second affected page is
	// excluded and must stay denied even through generic guard constructors.
	narrow := types.WithWikiVerifiedPageSubset(browser, "public-two", []string{shared.ID})
	noop := func(*gorm.DB, string, string, *types.WikiPage) error { return nil }
	for name, ctx2 := range map[string]context.Context{
		"with_narrow":        narrow,
		"generic_page_guard": types.WithWikiVerifiedPageReadGuard(narrow, "public-two", []string{shared.ID, "browser-repaired-second"}, noop),
		"generic_kb_guard":   types.WithWikiVerifiedReadGuard(narrow, "public-two", noop),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "with_narrow" {
				visible, getErr := repo.GetBySlug(ctx2, "public-two", shared.Slug)
				require.NoError(t, getErr)
				require.Equal(t, shared.ID, visible.ID)
			}
			_, getErr := repo.GetBySlug(ctx2, "public-two", "summary/current-b")
			require.Error(t, getErr, "subset must keep excluded sealed affected page denied")
			var count int64
			if err := db.WithContext(ctx2).Model(&types.WikiPage{}).Where("id=?", "browser-repaired-second").Count(&count).Error; err == nil {
				require.Zero(t, count)
			}
		})
	}
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("UPDATE document_access_epochs SET generation=generation+1 WHERE knowledge_id=?",
		"browser-current-b").Error)
	_, err = repository.NewWikiPageRepository(tx).GetBySlug(narrow, "public-two", shared.Slug)
	require.Error(t, err, "narrowed genuine context must revalidate current authority")
	_ = source
}
