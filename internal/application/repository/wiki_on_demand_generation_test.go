package repository_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedOnDemandDocument(t *testing.T, db *gorm.DB, id, parseStatus, enableStatus, content string) {
	t.Helper()
	var template types.Knowledge
	require.NoError(t, db.First(&template, "id=?", "public-two-doc").Error)
	template.ID = id
	template.Channel = "web"
	template.ParseStatus = parseStatus
	template.EnableStatus = enableStatus
	template.Title = "Title " + id
	require.NoError(t, db.Create(&template).Error)
	require.NoError(t, db.Create(&types.Chunk{
		ID:              id + "-chunk",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		KnowledgeID:     id,
		Content:         content,
		ChunkType:       "text",
		IsEnabled:       true,
	}).Error)
}

func TestWikiDocumentSelectionIgnoresSoftDeletedPagesAgainstCap(t *testing.T) {
	restore := repository.SetWikiGenerationEagerPageLimitForTest(4)
	t.Cleanup(restore)

	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(
		&types.TaskPendingOp{}, &types.WikiPageRevision{}, &types.KnowledgeProcessingSpan{},
	))
	db := types.EnableLegacyReadGuards(f.DB)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	// Seed 2 valid active pages (below eager cap of 4).
	seedCtx, err := repository.BeginWikiMCPGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		p := &types.WikiPage{
			ID:              fmt.Sprintf("active-page-%d", i),
			TenantID:        1,
			KnowledgeBaseID: "public-two",
			Slug:            fmt.Sprintf("concept/active-%d", i),
			Title:           fmt.Sprintf("Active %d", i),
			PageType:        types.WikiPageTypeConcept,
			Status:          types.WikiPageStatusPublished,
			Content:         fmt.Sprintf("ACTIVE_VERIFIED_BODY_%d", i),
			Summary:         fmt.Sprintf("Active summary %d", i),
			Version:         1,
			SourceRefs:      types.StringArray{"public-two-doc"},
			LastEditSource:  types.WikiEditSourcePipeline,
		}
		require.NoError(t, repo.Create(seedCtx, p))
	}

	// Seed 8 soft-deleted / isolated pages so total rows = 10 > 4 while active rows = 2 <= 4.
	deletedAt := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		require.NoError(t, db.Exec(
			`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
				`content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at) `+
				`VALUES(?,1,'public-two',?,?,?,?,?,?,?,1,'pipeline',?,?,?)`,
			fmt.Sprintf("deleted-page-%d", i),
			fmt.Sprintf("isolated/old-%d", i),
			fmt.Sprintf("Deleted %d", i),
			types.WikiPageTypeConcept,
			types.WikiPageStatusPublished,
			"SOFT_DELETED_MUST_NOT_COUNT_OR_LEAK",
			"deleted summary",
			`["public-two-doc"]`,
			deletedAt, deletedAt, deletedAt,
		).Error)
	}

	// Both retain=false and retain=true must succeed without counting soft-deleted rows against the cap.
	work, sel, err := repository.BeginWikiDocumentGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	require.True(t, sel.Eligible["public-two-doc"])
	require.Zero(t, sel.IsolatedPages)

	got, err := repo.GetBySlug(work, "public-two", "concept/active-0")
	require.NoError(t, err)
	require.Equal(t, "ACTIVE_VERIFIED_BODY_0", got.Content)
	_, err = repo.GetBySlug(work, "public-two", "isolated/old-0")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)

	refreshWork, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	got, err = repo.GetBySlug(refreshWork, "public-two", "concept/active-1")
	require.NoError(t, err)
	require.Equal(t, "ACTIVE_VERIFIED_BODY_1", got.Content)
}

func TestWikiOnDemandGenerationOverCapBoundedCandidateVerification(t *testing.T) {
	restore := repository.SetWikiGenerationEagerPageLimitForTest(4)
	t.Cleanup(restore)

	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(
		&types.TaskPendingOp{}, &types.WikiPageRevision{}, &types.KnowledgeProcessingSpan{},
	))
	db := types.EnableLegacyReadGuards(f.DB)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	seedOnDemandDocument(t, db, "doc-active", "finalizing", "enabled", "ACTIVE_DOC_CONTENT")
	seedOnDemandDocument(t, db, "doc-other-finalizing", "finalizing", "enabled", "OTHER_FINALIZING_CONTENT")
	seedOnDemandDocument(t, db, "doc-revoked", "completed", "enabled", "REVOKED_CONTENT")

	// Seed verified pages with traced per-source seals so each page's provenance
	// closure reflects its own inputs (matching real production traced writes).
	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	seedFor := func(source string, p *types.WikiPage) {
		t.Helper()
		tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, source)
		require.NoError(t, repo.Create(tracedSeed, p))
	}

	validPage := &types.WikiPage{
		ID:              "page-valid",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/valid-topic",
		Title:           "Valid Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "VERIFIED_VALID_BODY",
		Summary:         "Valid summary",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("public-two-doc", validPage)

	validSummary := &types.WikiPage{
		ID:              "page-valid-summary",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "summary/public-two-doc",
		Title:           "Valid Doc Summary",
		PageType:        types.WikiPageTypeSummary,
		Status:          types.WikiPageStatusPublished,
		Content:         "VERIFIED_DOC_SUMMARY_BODY",
		Summary:         "Verified doc summary line",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc|Doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("public-two-doc", validSummary)

	otherBatchPage := &types.WikiPage{
		ID:              "page-other-batch",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/other-batch-topic",
		Title:           "Other Batch Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "OTHER_BATCH_FINALIZING_BODY",
		Summary:         "Other batch summary",
		Version:         1,
		SourceRefs:      types.StringArray{"doc-other-finalizing"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("doc-other-finalizing", otherBatchPage)

	tamperedPage := &types.WikiPage{
		ID:              "page-tampered",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/tampered-topic",
		Title:           "Tampered Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "BEFORE_TAMPER",
		Summary:         "Tampered summary",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("public-two-doc", tamperedPage)

	staleSourcePage := &types.WikiPage{
		ID:              "page-stale-source",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/stale-source-topic",
		Title:           "Stale Source Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "STALE_SOURCE_BODY_MUST_NOT_LEAK",
		Summary:         "Stale source summary",
		Version:         1,
		SourceRefs:      types.StringArray{"doc-revoked"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("doc-revoked", staleSourcePage)

	// Mutate tamperedPage directly without re-sealing (including malicious historical
	// aliases and metadata), and re-insert stale seal to prove digest check catches it.
	var oldTamperedSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", tamperedPage.ID).Take(&oldTamperedSeal).Error)
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET content='TAMPERED_BODY_MUST_NOT_LEAK', `+
			`aliases='["TAMPERED_HIST_ALIAS_MUST_NOT_LEAK"]', `+
			`page_metadata='{"tampered_meta":"HIST_META_MUST_NOT_LEAK"}' WHERE id=?`,
		tamperedPage.ID,
	).Error)
	require.NoError(t, db.Create(&oldTamperedSeal).Error)

	// Attach historical aliases/metadata to staleSourcePage before disabling doc-revoked.
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET aliases='["REVOKED_HIST_ALIAS_MUST_NOT_LEAK"]', `+
			`page_metadata='{"revoked_meta":"HIST_META_MUST_NOT_LEAK"}' WHERE id=?`,
		staleSourcePage.ID,
	).Error)
	// Disable doc-revoked so page-stale-source becomes unauthorized / unverified.
	require.NoError(t, db.Model(&types.Knowledge{}).
		Where("id=?", "doc-revoked").Update("enable_status", "disabled").Error)

	// Add unsealed historical pages and an unsealed index page -> total active pages now > 4 (over eager cap!).
	now := time.Now().UTC()
	for _, row := range []struct {
		id, slug, title, ptype, content, aliases, meta string
	}{
		{
			"page-unsealed-1", "concept/unsealed-direct", "Unsealed Direct", types.WikiPageTypeConcept,
			"UNSEALED_DIRECT_OLD_BODY",
			`["UNSEALED_DIRECT_HIST_ALIAS_MUST_NOT_LEAK"]`,
			`{"old_secret":"UNSEALED_DIRECT_META_MUST_NOT_LEAK"}`,
		},
		{
			"page-unsealed-2", "concept/unsealed-read-first", "Unsealed Read First", types.WikiPageTypeConcept,
			"UNSEALED_READ_FIRST_OLD_BODY",
			`["UNSEALED_READ_FIRST_HIST_ALIAS_MUST_NOT_LEAK"]`,
			`{"old_secret":"UNSEALED_READ_FIRST_META_MUST_NOT_LEAK"}`,
		},
		{
			"page-old-index", "index", "Old Index", types.WikiPageTypeIndex,
			"UNSEALED_OLD_INDEX_BODY",
			`["OLD_INDEX_ALIAS_MUST_NOT_LEAK"]`,
			`{"old_index_meta":"OLD_INDEX_META_MUST_NOT_LEAK"}`,
		},
	} {
		require.NoError(t, db.Exec(
			`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
				`content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at) `+
				`VALUES(?,1,'public-two',?,?,?,?,?,?,?,?,?,1,'pipeline',?,?)`,
			row.id, row.slug, row.title, row.ptype, types.WikiPageStatusPublished,
			row.content, "old summary", row.aliases, row.meta, `["public-two-doc"]`, now, now,
		).Error)
	}

	// Add a cross-tenant row in the same KB ID (defensive check) and a soft-deleted row.
	require.NoError(t, db.Exec(
		`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
			`content,summary,source_refs,version,last_edit_source,created_at,updated_at) `+
			`VALUES('page-wrong-tenant',999,'public-two','concept/wrong-tenant','Wrong Tenant',`+
			`'concept','published','CROSS_TENANT_MUST_NOT_LEAK','s','["public-two-doc"]',1,'pipeline',?,?)`,
		now, now,
	).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
			`content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at) `+
			`VALUES('page-soft-deleted',1,'public-two','concept/soft-deleted','Soft Deleted',`+
			`'concept','published','SOFT_DELETED_MUST_NOT_LEAK','s','["public-two-doc"]',1,'pipeline',?,?,?)`,
		now, now, now,
	).Error)

	// Retain=false must still fail closed above cap (preserves single-tx bulk isolation bound).
	_, _, err = repository.BeginWikiDocumentGeneration(ctx, repo, "public-two")
	require.ErrorIs(t, err, repository.ErrWikiMCPUnverified)

	// Register SQL observer to verify ZERO full-KB `wiki_pages.id IN (...)` clauses occur in on-demand mode.
	var sawFullIDInList bool
	observer := "test:observe_on_demand_no_id_in"
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(observer, func(tx *gorm.DB) {
		sqlText := tx.Statement.SQL.String()
		if strings.Contains(sqlText, "wiki_pages") && strings.Contains(strings.ToLower(sqlText), ".id in (") {
			sawFullIDInList = true
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(observer)) })

	// Begin over-cap refresh generation for doc-active (active pages = 8 > 4).
	work, sel, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "doc-active")
	require.NoError(t, err)
	require.True(t, sel.Eligible["public-two-doc"])
	require.True(t, sel.Eligible["doc-active"])
	require.True(t, sel.Eligible["doc-other-finalizing"])
	require.Equal(t, "document_disabled", sel.Skipped["doc-revoked"])

	traced, _ := repository.StartWikiInputTrace(work, "doc-active")

	// 1. Valid page is readable; unsealed/tampered/stale-source/wrong-tenant/
	// soft-deleted/other-batch-single-source are excluded.
	got, err := repo.GetBySlug(traced, "public-two", validPage.Slug)
	require.NoError(t, err)
	require.Equal(t, validPage.Content, got.Content)
	require.NotEmpty(t, got.ReadETag)

	for _, excludedSlug := range []string{
		"concept/unsealed-read-first",
		"concept/tampered-topic",
		"concept/stale-source-topic",
		"concept/wrong-tenant",
		"concept/soft-deleted",
		"concept/other-batch-topic", // single-source finalizing from another batch -> prompt isolated!
	} {
		_, err := repo.GetBySlug(traced, "public-two", excludedSlug)
		require.ErrorIs(t, err, repository.ErrWikiPageNotFound, "excluded slug must not leak: %s", excludedSlug)
	}

	// 2. Bounded multi-row candidate queries return ONLY verified readable pages.
	bySlugs, err := repo.ListBySlugs(traced, "public-two", []string{
		validPage.Slug,
		"concept/unsealed-direct",
		"concept/tampered-topic",
		"concept/stale-source-topic",
		"concept/wrong-tenant",
		"concept/soft-deleted",
	})
	require.NoError(t, err)
	require.Len(t, bySlugs, 1)
	require.Contains(t, bySlugs, validPage.Slug)

	exists, err := repo.ExistsSlugs(traced, "public-two", []string{
		validPage.Slug, "concept/unsealed-direct", "concept/tampered-topic",
	})
	require.NoError(t, err)
	require.True(t, exists[validPage.Slug])
	require.False(t, exists["concept/unsealed-direct"])
	require.False(t, exists["concept/tampered-topic"])

	slugsByRef, err := repo.ListSlugsBySourceRef(traced, "public-two", "public-two-doc")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{validPage.Slug, validSummary.Slug}, slugsByRef)

	summaries, err := repo.ListSummariesByKnowledgeIDs(traced, "public-two", []string{"public-two-doc"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"public-two-doc": validSummary.Content}, summaries)

	similar, err := repo.FindSimilarPages(traced, "public-two", "Topic", []string{types.WikiPageTypeConcept}, 10)
	require.NoError(t, err)
	require.Len(t, similar, 1)
	require.Equal(t, validPage.Slug, similar[0].Slug)

	byNorm, err := repo.FindPagesByNormalizedTitles(traced, "public-two", types.WikiPageTypeConcept,
		[]string{"validtopic", "unsealeddirect", "tamperedtopic"})
	require.NoError(t, err)
	require.Len(t, byNorm, 1)
	require.Equal(t, validPage.Slug, byNorm[0].Slug)

	recent, err := repo.ListByTypeRecent(traced, "public-two", types.WikiPageTypeSummary, 10)
	require.NoError(t, err)
	require.Len(t, recent, 1)
	require.Equal(t, validSummary.Slug, recent[0].Slug)

	// 3. Write conflict safety: Create MUST NOT silently overwrite a valid verified page!
	writeTrace, _ := repository.StartWikiInputTrace(work, "doc-active")
	overwriteValid := &types.WikiPage{
		ID:              "forged-overwrite-valid",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            validPage.Slug,
		Title:           "Blind Overwrite",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "SHOULD_BE_REJECTED",
		Version:         1,
		SourceRefs:      types.StringArray{"doc-active"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	require.ErrorIs(t, repo.Create(writeTrace, overwriteValid), repository.ErrWikiPageConflict,
		"Create must never silently overwrite an existing verified page")

	// 4. Write replacement on unsealed/tampered/revoked slugs (BOTH after prior GetBySlug AND direct)
	// must lock FOR UPDATE, preserve WikiPageRevision, retain page ID, bump version, write valid seal,
	// AND NEVER inherit unverified historical aliases or page_metadata into the newly sealed row!
	for _, tc := range []struct {
		slug, oldID, oldContent, oldAlias, oldMetaSubstr string
	}{
		{
			"concept/unsealed-read-first", "page-unsealed-2", "UNSEALED_READ_FIRST_OLD_BODY",
			"UNSEALED_READ_FIRST_HIST_ALIAS_MUST_NOT_LEAK", "UNSEALED_READ_FIRST_META_MUST_NOT_LEAK",
		},
		{
			"concept/unsealed-direct", "page-unsealed-1", "UNSEALED_DIRECT_OLD_BODY",
			"UNSEALED_DIRECT_HIST_ALIAS_MUST_NOT_LEAK", "UNSEALED_DIRECT_META_MUST_NOT_LEAK",
		},
		{
			"concept/tampered-topic", tamperedPage.ID, "TAMPERED_BODY_MUST_NOT_LEAK",
			"TAMPERED_HIST_ALIAS_MUST_NOT_LEAK", "HIST_META_MUST_NOT_LEAK",
		},
		{
			"concept/stale-source-topic", staleSourcePage.ID, "STALE_SOURCE_BODY_MUST_NOT_LEAK",
			"REVOKED_HIST_ALIAS_MUST_NOT_LEAK", "HIST_META_MUST_NOT_LEAK",
		},
	} {
		replacement := &types.WikiPage{
			ID:              "new-id-" + tc.oldID,
			TenantID:        1,
			KnowledgeBaseID: "public-two",
			Slug:            tc.slug,
			Title:           "Replaced " + tc.oldID,
			PageType:        types.WikiPageTypeConcept,
			Status:          types.WikiPageStatusPublished,
			Content:         "FRESH_VERIFIED_REPLACEMENT_" + tc.oldID,
			Summary:         "Fresh summary",
			// Deliberately leave Aliases empty and set clean PageMetadata to prove
			// previous.Aliases / previous.PageMetadata are NEVER copied into the new proof.
			PageMetadata:   types.JSON(`{"fresh_verified":"ok"}`),
			Version:        1,
			SourceRefs:     types.StringArray{"doc-active"},
			LastEditSource: types.WikiEditSourcePipeline,
		}
		require.NoError(t, repo.Create(writeTrace, replacement))
		require.Equal(t, tc.oldID, replacement.ID, "replacement preserves historical page identity")
		require.Equal(t, 2, replacement.Version, "replacement increments version")
		require.Empty(t, replacement.Aliases, "unverified historical aliases must not enter replacement row")
		require.NotContains(t, string(replacement.PageMetadata), tc.oldMetaSubstr,
			"unverified historical metadata must not enter replacement row")

		var rev types.WikiPageRevision
		require.NoError(t, db.Where("page_id=? AND version=1", tc.oldID).Take(&rev).Error)
		require.Equal(t, tc.oldContent, rev.Content, "historical content preserved in wiki_page_revisions")
		require.Contains(t, []string(rev.Aliases), tc.oldAlias, "historical aliases retained only in revision audit")

		// Newly replaced & sealed page is immediately readable in this same generation with zero historical leaks!
		reloaded, err := repo.GetBySlug(writeTrace, "public-two", tc.slug)
		require.NoError(t, err)
		require.Equal(t, replacement.Content, reloaded.Content)
		require.Empty(t, reloaded.Aliases)
		require.NotContains(t, string(reloaded.PageMetadata), tc.oldMetaSubstr)
	}

	// 5. Finalize phase (activeInputs == nil) on over-cap KB: unsealed index is replaced with revision preserved
	// and zero historical aliases/metadata inherited.
	finalizeWork, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	_, err = repo.GetBySlug(finalizeWork, "public-two", "index")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
	freshIndex := &types.WikiPage{
		ID:              "new-index-id",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "index",
		Title:           "Index",
		PageType:        types.WikiPageTypeIndex,
		Status:          types.WikiPageStatusPublished,
		Content:         "FRESH_VERIFIED_INDEX_INTRO",
		Summary:         "FRESH_VERIFIED_INDEX_INTRO",
		Version:         1,
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(finalizeWork, freshIndex))
	require.Equal(t, "page-old-index", freshIndex.ID)
	require.Empty(t, freshIndex.Aliases)
	require.NotContains(t, string(freshIndex.PageMetadata), "OLD_INDEX_META_MUST_NOT_LEAK")
	var indexRev types.WikiPageRevision
	require.NoError(t, db.Where("page_id='page-old-index' AND version=1").Take(&indexRev).Error)
	require.Equal(t, "UNSEALED_OLD_INDEX_BODY", indexRev.Content)

	// 6. Concurrent external mutation advances wiki_mcp_kb_epochs -> on-demand read & write fail closed.
	require.NoError(t, db.Exec("UPDATE wiki_pages SET title='External Concurrent Edit' WHERE id=?", validPage.ID).Error)
	_, err = repo.GetBySlug(finalizeWork, "public-two", "index")
	require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)

	require.False(t, sawFullIDInList, "on-demand mode must never inject full-KB wiki_pages.id IN (...) clauses")
}

func TestWikiOnDemandGenerationOver20000ActivePages(t *testing.T) {
	// Exercise the REAL unmodified 20000 eager cap with 20,033 active pages (matching production scale).
	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(
		&types.TaskPendingOp{}, &types.WikiPageRevision{}, &types.KnowledgeProcessingSpan{},
	))
	db := types.EnableLegacyReadGuards(f.DB)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, "public-two-doc")
	valid := &types.WikiPage{
		ID:              "real-scale-valid",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/real-scale-valid",
		Title:           "Real Scale Valid",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "REAL_SCALE_VERIFIED_BODY",
		Summary:         "Verified",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(tracedSeed, valid))

	// Insert 20,032 additional active unsealed rows in one CTE statement -> total active pages = 20,033 > 20,000.
	now := time.Now().UTC()
	require.NoError(t, db.Exec(`WITH RECURSIVE seq(n) AS (
SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 20032
)
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'bulk-page-' || n, 1, 'public-two', 'concept/bulk-' || n, 'Bulk ' || n, 'concept', 'published',
'UNSEALED_BULK_BODY', 'bulk', '["public-two-doc"]', 1, 'pipeline', ?, ?
FROM seq`, now, now).Error)

	var activeCount int64
	require.NoError(t, db.Raw(
		"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
	).Scan(&activeCount).Error)
	require.EqualValues(t, 20033, activeCount)

	var sawFullIDIn bool
	observer := "test:real_scale_no_id_in"
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(observer, func(tx *gorm.DB) {
		sqlText := tx.Statement.SQL.String()
		if strings.Contains(sqlText, "wiki_pages") && strings.Contains(strings.ToLower(sqlText), ".id in (") {
			sawFullIDIn = true
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(observer)) })

	work, sel, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	require.True(t, sel.Eligible["public-two-doc"])

	traced, _ := repository.StartWikiInputTrace(work, "public-two-doc")
	got, err := repo.GetBySlug(traced, "public-two", valid.Slug)
	require.NoError(t, err)
	require.Equal(t, valid.Content, got.Content)

	_, err = repo.GetBySlug(traced, "public-two", "concept/bulk-1")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)

	// Replace one of the 20,032 unsealed bulk pages while preserving its historical revision.
	replacement := &types.WikiPage{
		ID:              "replace-bulk-1",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/bulk-1",
		Title:           "Bulk 1 Verified",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "VERIFIED_BULK_1_REPLACEMENT",
		Summary:         "Verified bulk 1",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(traced, replacement))
	require.Equal(t, "bulk-page-1", replacement.ID)
	require.Equal(t, 2, replacement.Version)
	var rev types.WikiPageRevision
	require.NoError(t, db.Where("page_id='bulk-page-1' AND version=1").Take(&rev).Error)
	require.Equal(t, "UNSEALED_BULK_BODY", rev.Content)

	require.False(t, sawFullIDIn)
}

func TestWikiOnDemandGenerationExcludesAndProtectsAssetHeldPages(t *testing.T) {
	restore := repository.SetWikiGenerationEagerPageLimitForTest(2)
	t.Cleanup(restore)

	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(
		&types.TaskPendingOp{}, &types.WikiPageRevision{}, &types.KnowledgeProcessingSpan{},
	))
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, "public-two-doc")
	held := &types.WikiPage{
		ID:              "page-asset-held",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/asset-held",
		Title:           "Asset Held",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "HELD_BODY_MUST_NOT_LEAK_OR_OVERWRITE",
		Summary:         "Held",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourceUser,
		LastEditorID:    "human-editor",
	}
	require.NoError(t, repo.Create(tracedSeed, held))

	// Add 2 extra active pages so total active pages = 3 > eager cap of 2.
	now := time.Now().UTC()
	for i := 0; i < 2; i++ {
		require.NoError(t, db.Exec(
			`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
				`content,summary,source_refs,version,last_edit_source,created_at,updated_at) `+
				`VALUES(?,1,'public-two',?,?, 'concept','published','EXTRA_UNSEALED','s',`+
				`'["public-two-doc"]',1,'pipeline',?,?)`,
			fmt.Sprintf("extra-active-%d", i),
			fmt.Sprintf("concept/extra-%d", i),
			fmt.Sprintf("Extra %d", i),
			now, now,
		).Error)
	}

	// Insert an unresolved asset hold on the human-authored page (non-reconstructible by pipeline).
	require.NoError(t, db.Exec(
		`INSERT INTO knowledge_asset_wiki_holds(tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at)
VALUES(1,'page-asset-held','trash-rec-1','public-two-doc',1,?)`, now,
	).Error)

	work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	traced, _ := repository.StartWikiInputTrace(work, "public-two-doc")

	// Held page must NEVER be returned by any read method.
	_, err = repo.GetBySlug(traced, "public-two", held.Slug)
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
	bySlugs, err := repo.ListBySlugs(traced, "public-two", []string{held.Slug})
	require.NoError(t, err)
	require.Empty(t, bySlugs)
	exists, err := repo.ExistsSlugs(traced, "public-two", []string{held.Slug})
	require.NoError(t, err)
	require.False(t, exists[held.Slug])

	// Blind Create targeting the uncaptured held slug MUST be rejected, never overwriting the retained asset!
	overwriteHeld := &types.WikiPage{
		ID:              "forged-overwrite-held",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            held.Slug,
		Title:           "Overwrite Held",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "MUST_NOT_OVERWRITE_HELD",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	require.ErrorIs(t, repo.Create(traced, overwriteHeld), repository.ErrWikiPageConflict)
}

func TestWikiDerivedRefreshInheritanceCommitTimeFences(t *testing.T) {
	restore := repository.SetWikiGenerationEagerPageLimitForTest(2)
	t.Cleanup(restore)

	f := documentaccess.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(
		&types.TaskPendingOp{}, &types.WikiPageRevision{}, &types.KnowledgeProcessingSpan{},
	))
	repo := repository.NewWikiPageRepository(f.DB)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		require.NoError(t, f.DB.Exec(
			`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
				`content,summary,aliases,page_metadata,source_refs,version,last_edit_source,`+
				`created_at,updated_at) `+
				`VALUES(?,1,'public-two',?,?,'concept','published','LEGACY_UNSEALED','s',`+
				`'["poison-alias"]','{"poison_key":"poison-val"}','["public-two-doc"]',`+
				`1,'pipeline',?,?)`,
			fmt.Sprintf("fence-page-%d", i),
			fmt.Sprintf("concept/fence-%d", i),
			fmt.Sprintf("Fence %d", i),
			now, now,
		).Error)
	}

	var locked types.WikiPage
	require.NoError(t, f.DB.Where("id='fence-page-0'").Take(&locked).Error)

	// 1. Forged target carrying non-empty PageID but missing server-only
	//    derivedRefreshVerified attestation MUST be rejected at commit time.
	work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	traced, _ := repository.StartWikiInputTrace(work, "public-two-doc")
	ok := repository.MutateWikiRefreshTargetForTest(
		traced, locked.Slug,
		func(target *repository.WikiDerivedRefreshTarget, _ bool) {
			*target = repository.WikiDerivedRefreshTarget{
				PageID:     locked.ID,
				Slug:       locked.Slug,
				PageType:   locked.PageType,
				Version:    locked.Version,
				BodyETag:   locked.BodyDependencyETag(),
				EditSource: locked.LastEditSource,
				SourceRefs: locked.SourceRefs,
			}
		},
	)
	require.True(t, ok)
	require.True(t, repository.ClearWikiRefreshVerifiedFlagForTest(traced, locked.Slug))

	err = repo.Create(traced, &types.WikiPage{
		ID:              "forged-derived-replace",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            locked.Slug,
		Title:           "Clean Rebuilt",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "CLEAN_REBUILT_BODY",
		Summary:         "Clean",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	})
	require.ErrorIs(t, err, repository.ErrWikiMCPUnverified)

	// 2. FreshFromVerifiedSource target with mismatched Version/ETag MUST fail
	//    with ErrWikiPageConflict rather than silently reusing the locked row.
	ok = repository.MutateWikiRefreshTargetForTest(
		traced, locked.Slug,
		func(target *repository.WikiDerivedRefreshTarget, _ bool) {
			target.FreshFromVerifiedSource = true
			target.Version = locked.Version + 99
		},
	)
	require.True(t, ok)
	err = repo.Create(traced, &types.WikiPage{
		ID:              "stale-fresh-target",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            locked.Slug,
		Title:           "Stale Target",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "STALE_TARGET_BODY",
		Summary:         "Stale",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	})
	require.ErrorIs(t, err, repository.ErrWikiPageConflict)

	// 3. Matching FreshFromVerifiedSource target succeeds cleanly and NEVER
	//    inherits historical poison aliases or metadata.
	ok = repository.MutateWikiRefreshTargetForTest(
		traced, locked.Slug,
		func(target *repository.WikiDerivedRefreshTarget, _ bool) {
			target.FreshFromVerifiedSource = true
			target.Version = locked.Version
			target.BodyETag = locked.BodyDependencyETag()
		},
	)
	require.True(t, ok)
	require.NoError(t, repo.Create(traced, &types.WikiPage{
		ID:              "clean-fresh-target",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            locked.Slug,
		Title:           "Fresh Rebuilt",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "FRESH_REBUILT_BODY",
		Summary:         "Fresh",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}))

	var after types.WikiPage
	require.NoError(t, f.DB.Where("id=?", locked.ID).Take(&after).Error)
	require.Empty(t, after.Aliases)
	require.NotContains(t, string(after.PageMetadata), "poison_key")
	require.NotContains(t, string(after.PageMetadata), "poison-val")
}
