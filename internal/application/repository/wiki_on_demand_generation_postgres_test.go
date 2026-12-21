package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func openOnDemandPostgresFixture(t *testing.T) (*documentaccess.Fixture, *gorm.DB) {
	t.Helper()
	if os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_ON_DEMAND_POSTGRES") == "1" {
			t.Fatal("REQUIRE_WIKI_ON_DEMAND_POSTGRES=1 requires FEISHU_LEGACY_TEST_DSN")
		}
		t.Skip("FEISHU_LEGACY_TEST_DSN not set; real PostgreSQL test skipped")
	}
	dsn := feishulegacy.PrivateDSN(t)
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(8)
	t.Cleanup(func() {
		require.NoError(t, pool.Close())
		parsed, parseErr := url.Parse(dsn)
		require.NoError(t, parseErr)
		name := strings.TrimPrefix(parsed.Path, "/")
		require.True(t, strings.HasPrefix(name, "feishu_atomic_test_"))
		require.NotContains(t, name, "\"")
		admin, adminErr := gorm.Open(postgres.Open(os.Getenv("FEISHU_LEGACY_TEST_DSN")), &gorm.Config{})
		require.NoError(t, adminErr)
		require.NoError(t, admin.Exec("DROP DATABASE \""+name+"\" WITH (FORCE)").Error)
		adminPool, poolErr := admin.DB()
		require.NoError(t, poolErr)
		require.NoError(t, adminPool.Close())
	})
	f := documentaccess.Seed(t, db)
	f.PreparePublished(t)
	// Match production guard ordering after the synthetic seed is complete.
	guarded, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(db))
	require.NoError(t, err)
	return f, guarded
}

func TestWikiOnDemandGenerationOver20000ActivePagesPostgres(t *testing.T) {
	_, db := openOnDemandPostgresFixture(t)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	seedOnDemandDocument(t, db, "pg-doc-active", "finalizing", "enabled", "POSTGRES_ACTIVE_DOC_CONTENT")
	seedOnDemandDocument(t, db, "pg-doc-revoked", "completed", "enabled", "POSTGRES_REVOKED_CONTENT")

	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)

	seedFor := func(source string, p *types.WikiPage) {
		t.Helper()
		tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, source)
		require.NoError(t, repo.Create(tracedSeed, p))
	}
	valid := &types.WikiPage{
		ID:              "pg-valid",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/pg-valid-topic",
		Title:           "Postgres Valid Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "POSTGRES_VERIFIED_VALID_BODY",
		Summary:         "Verified valid summary",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("public-two-doc", valid)

	tampered := &types.WikiPage{
		ID:              "pg-tampered",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/pg-tampered-topic",
		Title:           "Postgres Tampered Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "BEFORE_TAMPER",
		Summary:         "Tampered",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("public-two-doc", tampered)

	revoked := &types.WikiPage{
		ID:              "pg-revoked",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/pg-revoked-topic",
		Title:           "Postgres Revoked Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "REVOKED_BODY_MUST_NOT_LEAK",
		Summary:         "Revoked",
		Version:         1,
		SourceRefs:      types.StringArray{"pg-doc-revoked"},
		LastEditSource:  types.WikiEditSourcePipeline,
	}
	seedFor("pg-doc-revoked", revoked)

	held := &types.WikiPage{
		ID:              "pg-held",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/pg-held-topic",
		Title:           "Postgres Held Topic",
		PageType:        types.WikiPageTypeConcept,
		Status:          types.WikiPageStatusPublished,
		Content:         "HELD_BODY_MUST_NOT_LEAK",
		Summary:         "Held",
		Version:         1,
		SourceRefs:      types.StringArray{"public-two-doc"},
		LastEditSource:  types.WikiEditSourceUser,
		LastEditorID:    "human-owner",
	}
	seedFor("public-two-doc", held)

	// Tamper content/aliases/metadata while keeping a forged stale seal to prove seal digest check catches it.
	var oldTamperedSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='pg-tampered'").Take(&oldTamperedSeal).Error)
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET content='TAMPERED_PG_BODY', `+
			`aliases='["TAMPERED_PG_ALIAS_SECRET"]'::json, `+
			`page_metadata='{"old_tampered":"SECRET_META"}'::json WHERE id='pg-tampered'`,
	).Error)
	require.NoError(t, db.Create(&oldTamperedSeal).Error)

	// Add historical aliases/metadata to revoked page and disable its source.
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET aliases='["REVOKED_PG_ALIAS_SECRET"]'::json, `+
			`page_metadata='{"old_revoked":"SECRET_META"}'::json WHERE id='pg-revoked'`,
	).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).
		Where("id='pg-doc-revoked'").Update("enable_status", "disabled").Error)

	// Insert unresolved asset hold on human-authored held page.
	now := time.Now().UTC()
	require.NoError(t, db.Exec(
		`INSERT INTO knowledge_asset_wiki_holds(tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at)
VALUES(1,'pg-held','pg-trash-1','public-two-doc',1,?)`, now,
	).Error)

	// Bulk insert 20,029 unsealed active rows (with malicious historical aliases/metadata on bulk-1 & bulk-2)
	// + 500 soft-deleted rows -> total active = 20,033 > real 20,000 cap (no cap override!).
	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'pg-bulk-' || g, 1, 'public-two', 'concept/pg-bulk-' || g, 'Postgres Bulk Topic ' || g, 'concept', 'published',
       'UNSEALED_PG_BULK_BODY_' || g, 'bulk',
       CASE WHEN g <= 2 THEN ('["BULK_HIST_ALIAS_SECRET_' || g || '"]')::json ELSE '[]'::json END,
       CASE WHEN g <= 2 THEN ('{"bulk_hist_meta":"BULK_META_SECRET_' || g || '"}')::json ELSE '{}'::json END,
       '["public-two-doc"]'::json, 1, 'pipeline', ?, ?
FROM generate_series(1, 20029) AS g`, now, now).Error)

	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at)
SELECT 'pg-del-' || g, 1, 'public-two', 'isolated/pg-del-' || g, 'Deleted ' || g, 'concept', 'published',
       'SOFT_DELETED_SECRET', 'del', '["public-two-doc"]'::json, 1, 'pipeline', ?, ?, ?
FROM generate_series(1, 500) AS g`, now, now, now).Error)

	var activeCount int64
	require.NoError(t, db.Raw(
		"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
	).Scan(&activeCount).Error)
	require.EqualValues(t, 20033, activeCount)

	var sawFullIDIn bool
	observer := "test:pg_over_20000_no_id_in"
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(observer, func(tx *gorm.DB) {
		sqlText := tx.Statement.SQL.String()
		if strings.Contains(sqlText, "wiki_pages") && strings.Contains(strings.ToLower(sqlText), ".id in (") {
			sawFullIDIn = true
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(observer)) })

	// Begin over-cap refresh generation with REAL unmodified 20000 cap.
	work, sel, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "pg-doc-active")
	require.NoError(t, err)
	require.True(t, sel.Eligible["pg-doc-active"])
	require.True(t, sel.Eligible["public-two-doc"])
	require.Equal(t, "document_disabled", sel.Skipped["pg-doc-revoked"])

	readTrace, _ := repository.StartWikiInputTrace(work, "pg-doc-active")

	// Verify real PG pg_trgm, regexp_replace, jsonb @>, and exact reads admit ONLY valid page.
	got, err := repo.GetBySlug(readTrace, "public-two", valid.Slug)
	require.NoError(t, err)
	require.Equal(t, valid.Content, got.Content)

	for _, deniedSlug := range []string{
		"concept/pg-bulk-1", "concept/pg-tampered-topic", "concept/pg-revoked-topic",
		"concept/pg-held-topic", "isolated/pg-del-1",
	} {
		_, err := repo.GetBySlug(readTrace, "public-two", deniedSlug)
		require.ErrorIs(t, err, repository.ErrWikiPageNotFound, "must not expose %s", deniedSlug)
	}

	similar, err := repo.FindSimilarPages(
		readTrace, "public-two", "Postgres Valid Topic", []string{types.WikiPageTypeConcept}, 10,
	)
	require.NoError(t, err)
	require.Len(t, similar, 1)
	require.Equal(t, valid.Slug, similar[0].Slug)

	byRef, err := repo.ListSlugsBySourceRef(readTrace, "public-two", "public-two-doc")
	require.NoError(t, err)
	require.Equal(t, []string{valid.Slug}, byRef)

	byNorm, err := repo.FindPagesByNormalizedTitles(readTrace, "public-two", types.WikiPageTypeConcept,
		[]string{"postgresvalidtopic", "postgresbulktopic1", "postgrestamperedtopic"})
	require.NoError(t, err)
	require.Len(t, byNorm, 1)
	require.Equal(t, valid.Slug, byNorm[0].Slug)

	// Verify write safety on real PG: valid & held slugs cannot be overwritten via Create.
	writeTrace, _ := repository.StartWikiInputTrace(work, "pg-doc-active")
	for _, protectedSlug := range []string{valid.Slug, held.Slug} {
		err := repo.Create(writeTrace, &types.WikiPage{
			ID: "forged-" + protectedSlug, TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: protectedSlug, Title: "Overwrite", PageType: types.WikiPageTypeConcept,
			Status: types.WikiPageStatusPublished, Content: "FORGED", Version: 1,
			SourceRefs: types.StringArray{"pg-doc-active"}, LastEditSource: types.WikiEditSourcePipeline,
		})
		require.ErrorIs(t, err, repository.ErrWikiPageConflict, "protected slug %s must refuse Create", protectedSlug)
	}

	// Replace unsealed (read-first & direct), tampered, and revoked slugs:
	// verify ZERO historical aliases/metadata are inherited into the newly sealed rows.
	for _, tc := range []struct {
		slug, oldID, oldAlias, oldMeta string
	}{
		{"concept/pg-bulk-1", "pg-bulk-1", "BULK_HIST_ALIAS_SECRET_1", "BULK_META_SECRET_1"},
		{"concept/pg-bulk-2", "pg-bulk-2", "BULK_HIST_ALIAS_SECRET_2", "BULK_META_SECRET_2"},
		{"concept/pg-tampered-topic", "pg-tampered", "TAMPERED_PG_ALIAS_SECRET", "SECRET_META"},
		{"concept/pg-revoked-topic", "pg-revoked", "REVOKED_PG_ALIAS_SECRET", "SECRET_META"},
	} {
		replacement := &types.WikiPage{
			ID:              "fresh-" + tc.oldID,
			TenantID:        1,
			KnowledgeBaseID: "public-two",
			Slug:            tc.slug,
			Title:           "Fresh " + tc.oldID,
			PageType:        types.WikiPageTypeConcept,
			Status:          types.WikiPageStatusPublished,
			Content:         "FRESH_PG_CONTENT_" + tc.oldID,
			Summary:         "Fresh",
			PageMetadata:    types.JSON(`{"fresh_pg":true}`),
			Version:         1,
			SourceRefs:      types.StringArray{"pg-doc-active"},
			LastEditSource:  types.WikiEditSourcePipeline,
		}
		require.NoError(t, repo.Create(writeTrace, replacement))
		require.Equal(t, tc.oldID, replacement.ID)
		require.Equal(t, 2, replacement.Version)
		require.Empty(t, replacement.Aliases)
		require.NotContains(t, string(replacement.PageMetadata), tc.oldMeta)

		var rev types.WikiPageRevision
		require.NoError(t, db.Where("page_id=? AND version=1", tc.oldID).Take(&rev).Error)
		require.Contains(t, []string(rev.Aliases), tc.oldAlias)

		reloaded, err := repo.GetBySlug(writeTrace, "public-two", tc.slug)
		require.NoError(t, err)
		require.Empty(t, reloaded.Aliases)
		require.NotContains(t, string(reloaded.PageMetadata), tc.oldMeta)
	}

	require.False(t, sawFullIDIn, "on-demand PG path must never inject full-KB wiki_pages.id IN (...)")
}

func TestWikiOnDemandGenerationConcurrentSlugAndEpochPostgres(t *testing.T) {
	restore := repository.SetWikiGenerationEagerPageLimitForTest(4)
	t.Cleanup(restore)

	_, db := openOnDemandPostgresFixture(t)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	now := time.Now().UTC()
	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'pg-race-' || g, 1, 'public-two', 'concept/pg-race-' || g, 'Race ' || g, 'concept', 'published',
       'UNSEALED_RACE_OLD_' || g, 'race', '["public-two-doc"]'::json, 1, 'pipeline', ?, ?
FROM generate_series(1, 6) AS g`, now, now).Error)

	t.Run("dual_writers_same_existing_unsealed_slug", func(t *testing.T) {
		workA, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)
		workB, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)

		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for idx, w := range []context.Context{workA, workB} {
			wg.Add(1)
			go func(i int, genCtx context.Context) {
				defer wg.Done()
				traced, _ := repository.StartWikiInputTrace(genCtx, "public-two-doc")
				<-start
				errs[i] = repo.Create(traced, &types.WikiPage{
					ID: fmt.Sprintf("race-existing-%d", i), TenantID: 1, KnowledgeBaseID: "public-two",
					Slug: "concept/pg-race-1", Title: fmt.Sprintf("Winner %d", i),
					PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
					Content: fmt.Sprintf("WINNER_BODY_%d", i), Summary: "winner", Version: 1,
					SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
				})
			}(idx, w)
		}
		close(start)
		wg.Wait()

		succeeded := 0
		for _, err := range errs {
			if err == nil {
				succeeded++
			} else {
				require.True(t,
					errors.Is(err, repository.ErrWikiMCPInputsChanged) ||
						errors.Is(err, repository.ErrWikiPageConflict),
					"loser must fail closed with epoch or conflict error, got: %v", err)
			}
		}
		require.Equal(t, 1, succeeded, "exactly one concurrent writer may replace the existing unsealed slug")

		var revs int64
		require.NoError(t, db.Model(&types.WikiPageRevision{}).Where("page_id='pg-race-1'").Count(&revs).Error)
		require.EqualValues(t, 1, revs, "exactly one historical revision preserved")
		var sealCount int64
		require.NoError(t, db.Model(&repository.WikiMCPProvenance{}).
			Where("page_id='pg-race-1'").Count(&sealCount).Error)
		require.EqualValues(t, 1, sealCount, "winning replacement must carry a valid seal")
	})

	t.Run("dual_writers_same_new_slug", func(t *testing.T) {
		workA, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)
		workB, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)

		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for idx, w := range []context.Context{workA, workB} {
			wg.Add(1)
			go func(i int, genCtx context.Context) {
				defer wg.Done()
				traced, _ := repository.StartWikiInputTrace(genCtx, "public-two-doc")
				<-start
				errs[i] = repo.Create(traced, &types.WikiPage{
					ID: fmt.Sprintf("race-new-%d", i), TenantID: 1, KnowledgeBaseID: "public-two",
					Slug: "concept/pg-race-brand-new", Title: fmt.Sprintf("New %d", i),
					PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
					Content: fmt.Sprintf("NEW_BODY_%d", i), Summary: "new", Version: 1,
					SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
				})
			}(idx, w)
		}
		close(start)
		wg.Wait()

		succeeded := 0
		for _, err := range errs {
			if err == nil {
				succeeded++
			}
		}
		require.Equal(t, 1, succeeded, "exactly one concurrent writer may insert the brand-new slug")

		var page types.WikiPage
		require.NoError(t, db.Where(
			"knowledge_base_id='public-two' AND slug='concept/pg-race-brand-new'",
		).Take(&page).Error)
		var sealCount int64
		require.NoError(t, db.Model(&repository.WikiMCPProvenance{}).
			Where("page_id=?", page.ID).Count(&sealCount).Error)
		require.EqualValues(t, 1, sealCount, "winning insert must carry a valid seal")
	})

	t.Run("external_epoch_drift_between_verify_and_write", func(t *testing.T) {
		work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
		require.NoError(t, err)
		traced, _ := repository.StartWikiInputTrace(work, "public-two-doc")

		got, err := repo.GetBySlug(traced, "public-two", "concept/pg-race-brand-new")
		require.NoError(t, err)
		require.NotEmpty(t, got.ID)

		// External concurrent edit fires PostgreSQL wiki_mcp_mutation trigger, advancing wiki_mcp_kb_epochs.
		require.NoError(t, db.Exec("UPDATE wiki_pages SET title='External Edit' WHERE id='pg-race-6'").Error)

		_, err = repo.GetBySlug(traced, "public-two", "concept/pg-race-brand-new")
		require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)

		err = repo.Create(traced, &types.WikiPage{
			ID: "after-epoch-drift", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/pg-race-2", Title: "After Drift",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "MUST_FAIL_ON_DRIFT", Summary: "drift", Version: 1,
			SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
		})
		require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
	})
}

func TestWikiEagerEWEBShapeAndDerivedRefreshGuardsPostgres(t *testing.T) {
	t.Run("eweb_5949_active_plus_15000_soft_deleted_eager_mode", func(t *testing.T) {
		_, db := openOnDemandPostgresFixture(t)
		repo := repository.NewWikiPageRepository(db)
		ctx := types.WithExecutionTenant(context.Background(), 1)

		seedOnDemandDocument(t, db, "eweb-doc-active", "finalizing", "enabled", "EWEB_ACTIVE_DOC_CONTENT")
		seedOnDemandDocument(t, db, "eweb-doc-revoked", "completed", "enabled", "EWEB_REVOKED_CONTENT")
		seedOnDemandDocument(t, db, "eweb-doc-stale", "completed", "enabled", "EWEB_STALE_V1_CONTENT")

		seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
		require.NoError(t, err)
		seedFor := func(source string, p *types.WikiPage) {
			t.Helper()
			tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, source)
			require.NoError(t, repo.Create(tracedSeed, p))
		}

		valid := &types.WikiPage{
			ID: "eweb-valid", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/eweb-valid", Title: "EWEB Valid Topic",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "EWEB_VERIFIED_VALID_BODY", Summary: "Valid", Version: 1,
			SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
		}
		seedFor("public-two-doc", valid)

		tampered := &types.WikiPage{
			ID: "eweb-tampered", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/eweb-tampered", Title: "EWEB Tampered Topic",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "BEFORE_TAMPER", Summary: "Tampered", Version: 1,
			SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
		}
		seedFor("public-two-doc", tampered)

		revoked := &types.WikiPage{
			ID: "eweb-revoked", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/eweb-revoked", Title: "EWEB Revoked Topic",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "EWEB_REVOKED_BODY_SECRET", Summary: "Revoked", Version: 1,
			SourceRefs: types.StringArray{"eweb-doc-revoked"}, LastEditSource: types.WikiEditSourcePipeline,
		}
		seedFor("eweb-doc-revoked", revoked)

		staleSrc := &types.WikiPage{
			ID: "eweb-stale-src", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/eweb-stale-src", Title: "EWEB Stale Source Topic",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "EWEB_STALE_SRC_BODY_SECRET", Summary: "Stale", Version: 1,
			Aliases:      types.StringArray{"EWEB_STALE_ALIAS_SECRET"},
			PageMetadata: types.JSON(`{"old_stale":"EWEB_STALE_META_SECRET"}`),
			SourceRefs:   types.StringArray{"eweb-doc-stale"}, LastEditSource: types.WikiEditSourcePipeline,
		}
		seedFor("eweb-doc-stale", staleSrc)

		held := &types.WikiPage{
			ID: "eweb-held", TenantID: 1, KnowledgeBaseID: "public-two",
			Slug: "concept/eweb-held", Title: "EWEB Held Topic",
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
			Content: "EWEB_HELD_BODY_SECRET", Summary: "Held", Version: 1,
			SourceRefs:     types.StringArray{"public-two-doc"},
			LastEditSource: types.WikiEditSourceUser, LastEditorID: "human-owner",
		}
		seedFor("public-two-doc", held)

		// Tamper content/aliases/metadata while keeping a forged stale seal.
		var oldTamperedSeal repository.WikiMCPProvenance
		require.NoError(t, db.Where("page_id='eweb-tampered'").Take(&oldTamperedSeal).Error)
		require.NoError(t, db.Exec(
			`UPDATE wiki_pages SET content='EWEB_TAMPERED_BODY', `+
				`aliases='["EWEB_TAMPERED_ALIAS_SECRET"]'::json, `+
				`page_metadata='{"old_tampered":"EWEB_TAMPERED_META_SECRET"}'::json `+
				`WHERE id='eweb-tampered'`,
		).Error)
		require.NoError(t, db.Create(&oldTamperedSeal).Error)

		// Attach malicious historical aliases/metadata to revoked page and disable its source.
		require.NoError(t, db.Exec(
			`UPDATE wiki_pages SET aliases='["EWEB_REVOKED_ALIAS_SECRET"]'::json, `+
				`page_metadata='{"old_revoked":"EWEB_REVOKED_META_SECRET"}'::json `+
				`WHERE id='eweb-revoked'`,
		).Error)
		require.NoError(t, db.Model(&types.Knowledge{}).
			Where("id='eweb-doc-revoked'").Update("enable_status", "disabled").Error)

		// Advance eweb-doc-stale version so eweb-stale-src fails verification in eager scan.
		require.NoError(t, db.Model(&types.Knowledge{}).
			Where("id='eweb-doc-stale'").Update("title", "EWEB Stale V2 Title").Error)

		now := time.Now().UTC()
		require.NoError(t, db.Exec(
			`INSERT INTO knowledge_asset_wiki_holds(`+
				`tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at`+
				`) VALUES(1,'eweb-held','eweb-trash-1','public-two-doc',1,?)`, now,
		).Error)

		// 5 seeded + 5,944 unsealed active = 5,949 active (EWEB shape, <= real 20,000 cap),
		// plus 15,000 soft-deleted/isolated historical rows -> 20,949 total rows > 20,000!
		require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'eweb-bulk-' || g, 1, 'public-two', 'concept/eweb-bulk-' || g, 'EWEB Bulk ' || g, 'concept', 'published',
       'EWEB_UNSEALED_BODY_' || g, 'bulk',
       CASE WHEN g <= 2 THEN ('["EWEB_UNSEALED_ALIAS_SECRET_' || g || '"]')::json ELSE '[]'::json END,
       CASE WHEN g <= 2 THEN ('{"old_bulk":"EWEB_UNSEALED_META_SECRET_' || g || '"}')::json ELSE '{}'::json END,
       '["public-two-doc"]'::json, 1, 'pipeline', ?, ?
FROM generate_series(1, 5944) AS g`, now, now).Error)

		require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at,deleted_at)
SELECT 'eweb-del-' || g, 1, 'public-two', 'isolated/eweb-del-' || g, 'Deleted ' || g, 'concept', 'published',
       'EWEB_SOFT_DELETED_SECRET', 'del', '["EWEB_DEL_ALIAS_SECRET"]'::json,
       '{"old_del":"EWEB_DEL_META_SECRET"}'::json, '["public-two-doc"]'::json, 1, 'pipeline', ?, ?, ?
FROM generate_series(1, 15000) AS g`, now, now, now).Error)

		var activeCount, totalCount int64
		require.NoError(t, db.Raw(
			"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
		).Scan(&activeCount).Error)
		require.NoError(t, db.Raw(
			"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two'",
		).Scan(&totalCount).Error)
		require.EqualValues(t, 5949, activeCount)
		require.EqualValues(t, 20949, totalCount)

		// Begin refresh generation under REAL unmodified 20,000 eager cap -> enters eager branch!
		work, sel, err := repository.BeginWikiDocumentRefreshGeneration(
			ctx, repo, "public-two", "eweb-doc-active",
		)
		require.NoError(t, err)
		require.True(t, sel.Eligible["eweb-doc-active"])
		require.Equal(t, "document_disabled", sel.Skipped["eweb-doc-revoked"])

		readTrace, _ := repository.StartWikiInputTrace(work, "eweb-doc-active")

		// Only valid page is readable; unsealed/tampered/revoked/stale/held/deleted are hidden.
		got, err := repo.GetBySlug(readTrace, "public-two", valid.Slug)
		require.NoError(t, err)
		require.Equal(t, valid.Content, got.Content)
		// The production legacy query guard restricts eager reads to the
		// generation's verified page IDs before AfterFind can load a stale row.
		for _, deniedSlug := range []string{
			"concept/eweb-bulk-1", "concept/eweb-tampered", "concept/eweb-revoked",
			"concept/eweb-stale-src", "concept/eweb-held", "isolated/eweb-del-1",
		} {
			page, err := repo.GetBySlug(readTrace, "public-two", deniedSlug)
			require.Nil(t, page, "eager read must hide %s", deniedSlug)
			require.ErrorIs(t, err, repository.ErrWikiPageNotFound, "eager read must hide %s", deniedSlug)
		}

		// Historical revision read fence: generation contexts must never read wiki_page_revisions.
		_, _, err = repo.ListRevisions(readTrace, "public-two", valid.ID, 10, 0)
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		_, err = repo.GetRevision(readTrace, "public-two", valid.ID, 1)
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)

		// Protected valid and held slugs refuse Create overwrite.
		writeTrace, _ := repository.StartWikiInputTrace(work, "eweb-doc-active")
		for _, protectedSlug := range []string{valid.Slug, held.Slug} {
			err := repo.Create(writeTrace, &types.WikiPage{
				ID: "forged-" + protectedSlug, TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: protectedSlug, Title: "Overwrite", PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished, Content: "FORGED", Version: 1,
				SourceRefs: types.StringArray{"eweb-doc-active"}, LastEditSource: types.WikiEditSourcePipeline,
			})
			require.Error(t, err, "protected slug %s must refuse Create in eager mode", protectedSlug)
		}

		// Replace unsealed (read-first & direct), tampered, revoked, and stale-source pages in EAGER mode:
		// ZERO historical aliases or metadata may enter the newly sealed rows!
		cases := []struct {
			slug, oldID, oldAlias, oldMeta string
		}{
			{"concept/eweb-bulk-1", "eweb-bulk-1", "EWEB_UNSEALED_ALIAS_SECRET_1", "EWEB_UNSEALED_META_SECRET_1"},
			{"concept/eweb-bulk-2", "eweb-bulk-2", "EWEB_UNSEALED_ALIAS_SECRET_2", "EWEB_UNSEALED_META_SECRET_2"},
			{"concept/eweb-tampered", "eweb-tampered", "EWEB_TAMPERED_ALIAS_SECRET", "EWEB_TAMPERED_META_SECRET"},
			{"concept/eweb-revoked", "eweb-revoked", "EWEB_REVOKED_ALIAS_SECRET", "EWEB_REVOKED_META_SECRET"},
			{"concept/eweb-stale-src", "eweb-stale-src", "EWEB_STALE_ALIAS_SECRET", "EWEB_STALE_META_SECRET"},
		}
		for _, tc := range cases {
			replacement := &types.WikiPage{
				ID: "fresh-" + tc.oldID, TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: tc.slug, Title: "Fresh " + tc.oldID,
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "FRESH_EAGER_BODY_" + tc.oldID, Summary: "Fresh",
				PageMetadata: types.JSON(`{"fresh_eager":true}`), Version: 1,
				SourceRefs: types.StringArray{"eweb-doc-active"}, LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(writeTrace, replacement))
			require.Equal(t, tc.oldID, replacement.ID)
			require.Equal(t, 2, replacement.Version)
			require.Empty(t, replacement.Aliases, "eager replace of %s must not inherit old aliases", tc.slug)
			require.NotContains(t, string(replacement.PageMetadata), tc.oldMeta)

			var rev types.WikiPageRevision
			require.NoError(t, db.Where("page_id=? AND version=1", tc.oldID).Take(&rev).Error)
			require.Contains(t, []string(rev.Aliases), tc.oldAlias)
			// Prove denial against a real preserved revision, not an empty history.
			_, _, err = repo.ListRevisions(writeTrace, "public-two", tc.oldID, 10, 0)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
			_, err = repo.GetRevision(writeTrace, "public-two", tc.oldID, 1)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)

			// Re-reading in a second eager generation session sees ONLY clean newly sealed fields.
			reloaded, err := repo.GetBySlug(writeTrace, "public-two", tc.slug)
			require.NoError(t, err)
			require.Empty(t, reloaded.Aliases)
			require.NotContains(t, string(reloaded.PageMetadata), tc.oldMeta)
		}

		// Active page count stays 5,949 (no pages deleted) and second session reads clean replacements.
		var afterActive int64
		require.NoError(t, db.Raw(
			"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
		).Scan(&afterActive).Error)
		require.EqualValues(t, 5949, afterActive)

		batch2, _, err := repository.BeginWikiDocumentRefreshGeneration(
			ctx, repo, "public-two", "eweb-doc-active",
		)
		require.NoError(t, err)
		b2Trace, _ := repository.StartWikiInputTrace(batch2, "eweb-doc-active")
		for _, tc := range cases {
			got2, err := repo.GetBySlug(b2Trace, "public-two", tc.slug)
			require.NoError(t, err)
			require.Empty(t, got2.Aliases)
			require.NotContains(t, string(got2.PageMetadata), tc.oldMeta)
		}
	})

	t.Run("explicit_derived_refresh_positive_and_negative_rejections", func(t *testing.T) {
		setupSealedStalePage := func(
			t *testing.T, slug string,
		) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage) {
			t.Helper()
			_, db := openOnDemandPostgresFixture(t)
			repo := repository.NewWikiPageRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			initCtx, err := repository.BeginWikiMCPGeneration(ctx, repo, "public-two")
			require.NoError(t, err)
			old := &types.WikiPage{
				ID: "derived-target-page", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: slug, Title: "Derived Topic",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "OLD_SEALED_BODY", Summary: "Old",
				Aliases:      types.StringArray{"retained-verified-alias"},
				PageMetadata: types.JSON(`{"verified_note":"keep-on-derived-refresh"}`),
				Version:      1, SourceRefs: types.StringArray{"public-two-doc"},
				LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(initCtx, old))
			require.NoError(t, db.Model(&types.Knowledge{}).
				Where("id='public-two-doc'").Update("title", "Published V2").Error)
			return db, repo, old
		}

		// Positive case: genuine BeginWikiPublishedSourceRefresh retains verified aliases/metadata + revision proof.
		t.Run("valid_explicit_derived_refresh_target_succeeds", func(t *testing.T) {
			db, repo, old := setupSealedStalePage(t, "concept/derived-valid")
			ctx := types.WithExecutionTenant(context.Background(), 1)
			work, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", "public-two-doc")
			require.NoError(t, err)
			page, err := repo.GetBySlug(work, "public-two", old.Slug)
			require.Nil(t, page)
			require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
			_, _, err = repo.ListRevisions(work, "public-two", old.ID, 10, 0)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)

			candidate := &types.WikiPage{
				ID: "derived-new", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: old.Slug, Title: "Derived Topic V2",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "NEW_VERIFIED_DERIVED_BODY", Summary: "New",
				PageMetadata: types.JSON(`{"refresh_marker":"v2"}`), Version: 1,
				SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(work, candidate))
			require.Equal(t, old.ID, candidate.ID)
			require.Equal(t, 2, candidate.Version)
			require.Equal(t, types.StringArray{"retained-verified-alias"}, candidate.Aliases)
			require.Contains(t, string(candidate.PageMetadata), "keep-on-derived-refresh")
			require.Contains(t, string(candidate.PageMetadata), "refresh_marker")
			require.Contains(t, string(candidate.PageMetadata), "wiki_derived_revision_proofs")

			var rev types.WikiPageRevision
			require.NoError(t, db.Where("page_id=? AND version=1", old.ID).Take(&rev).Error)
			require.Equal(t, old.Content, rev.Content)
			_, _, err = repo.ListRevisions(work, "public-two", old.ID, 10, 0)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
			_, err = repo.GetRevision(work, "public-two", old.ID, 1)
			require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		})

		// Negative rejection cases: wrong page, expired version/ETag, unverified PageID,
		// forged AssetReconstruction, AlreadyProduced, concurrent seal deletion, hold, and source revocation.
		negCases := []struct {
			name    string
			wantErr error
			tamper  func(t *testing.T, db *gorm.DB, work context.Context, old *types.WikiPage)
		}{
			{
				name:    "wrong_page_id_rejected",
				wantErr: repository.ErrWikiPageConflict,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.MutateWikiRefreshTargetForTest(work, old.Slug,
						func(target *repository.WikiDerivedRefreshTarget, ok bool) {
							require.True(t, ok)
							target.PageID = "different-page-id"
						}))
				},
			},
			{
				name:    "expired_version_rejected",
				wantErr: repository.ErrWikiPageConflict,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.MutateWikiRefreshTargetForTest(work, old.Slug,
						func(target *repository.WikiDerivedRefreshTarget, ok bool) {
							require.True(t, ok)
							target.Version = old.Version + 1
						}))
				},
			},
			{
				name:    "expired_body_etag_rejected",
				wantErr: repository.ErrWikiPageConflict,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.MutateWikiRefreshTargetForTest(work, old.Slug,
						func(target *repository.WikiDerivedRefreshTarget, ok bool) {
							require.True(t, ok)
							target.BodyETag = "stale-body-etag"
						}))
				},
			},
			{
				name:    "unverified_non_empty_page_id_rejected",
				wantErr: repository.ErrWikiMCPUnverified,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.ClearWikiRefreshVerifiedFlagForTest(work, old.Slug))
				},
			},
			{
				name:    "forged_asset_reconstruction_without_repair_snapshot_rejected",
				wantErr: repository.ErrWikiMCPUnverified,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.MutateWikiRefreshTargetForTest(work, old.Slug,
						func(target *repository.WikiDerivedRefreshTarget, ok bool) {
							require.True(t, ok)
							target.AssetReconstruction = true
							target.FreshFromVerifiedSource = true
						}))
				},
			},
			{
				name:    "already_produced_target_rejected",
				wantErr: repository.ErrWikiPageConflict,
				tamper: func(t *testing.T, _ *gorm.DB, work context.Context, old *types.WikiPage) {
					require.True(t, repository.MutateWikiRefreshTargetForTest(work, old.Slug,
						func(target *repository.WikiDerivedRefreshTarget, ok bool) {
							require.True(t, ok)
							target.AlreadyProduced = true
						}))
				},
			},
			{
				name:    "concurrent_seal_deletion_rejected",
				wantErr: repository.ErrWikiMCPUnverified,
				tamper: func(t *testing.T, db *gorm.DB, _ context.Context, old *types.WikiPage) {
					require.NoError(t, db.Exec("DELETE FROM wiki_mcp_provenance WHERE page_id=?", old.ID).Error)
				},
			},
			{
				name:    "concurrent_unresolved_hold_rejected",
				wantErr: repository.ErrWikiPageConflict,
				tamper: func(t *testing.T, db *gorm.DB, _ context.Context, old *types.WikiPage) {
					require.NoError(t, db.Exec(
						`INSERT INTO knowledge_asset_wiki_holds(`+
							`tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at`+
							`) VALUES(1,?,'neg-trash','public-two-doc',1,?)`,
						old.ID, time.Now().UTC(),
					).Error)
				},
			},
			{
				name:    "concurrent_source_revocation_rejected",
				wantErr: repository.ErrWikiMCPUnverified,
				tamper: func(t *testing.T, db *gorm.DB, _ context.Context, _ *types.WikiPage) {
					require.NoError(t, db.Model(&types.Knowledge{}).
						Where("id='public-two-doc'").Update("enable_status", "disabled").Error)
				},
			},
		}
		for _, tc := range negCases {
			t.Run(tc.name, func(t *testing.T) {
				db, repo, old := setupSealedStalePage(t, "concept/derived-neg")
				ctx := types.WithExecutionTenant(context.Background(), 1)
				work, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", "public-two-doc")
				require.NoError(t, err)
				tc.tamper(t, db, work, old)
				sqlDB, err := db.DB()
				require.NoError(t, err)
				const holdQuery = `SELECT COALESCE(jsonb_agg(to_jsonb(h) ORDER BY h.trash_record_id)::text,'[]')
 FROM knowledge_asset_wiki_holds h WHERE h.tenant_id=1 AND h.page_id=$1`
				var holdsBefore string
				require.NoError(t, sqlDB.QueryRowContext(ctx, holdQuery, old.ID).Scan(&holdsBefore))

				err = repo.Create(work, &types.WikiPage{
					ID: "neg-candidate", TenantID: 1, KnowledgeBaseID: "public-two",
					Slug: old.Slug, Title: "Rejected",
					PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
					Content: "MUST_NOT_COMMIT", Summary: "No", Version: 1,
					SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
				})
				require.ErrorIs(t, err, tc.wantErr)

				// Observe storage through sql.DB; ORM reads correctly hide held rows.
				var content string
				var version int
				var deletedAt sql.NullTime
				require.NoError(t, sqlDB.QueryRowContext(ctx,
					"SELECT content,version,deleted_at FROM wiki_pages WHERE tenant_id=1 AND id=$1", old.ID).
					Scan(&content, &version, &deletedAt))
				require.Equal(t, old.Content, content)
				require.Equal(t, old.Version, version)
				require.False(t, deletedAt.Valid, "rejected target must not be deleted")
				var revCount int64
				require.NoError(t, sqlDB.QueryRowContext(ctx,
					"SELECT count(*) FROM wiki_page_revisions WHERE tenant_id=1 AND page_id=$1", old.ID).
					Scan(&revCount))
				require.Zero(t, revCount, "rejected target must leave zero revisions")
				var holdsAfter string
				require.NoError(t, sqlDB.QueryRowContext(ctx, holdQuery, old.ID).Scan(&holdsAfter))
				require.JSONEq(t, holdsBefore, holdsAfter, "rejected target must leave holds unchanged")
				if tc.name == "concurrent_unresolved_hold_rejected" {
					var unresolved int64
					require.NoError(t, sqlDB.QueryRowContext(ctx,
						"SELECT count(*) FROM knowledge_asset_wiki_holds "+
							"WHERE tenant_id=1 AND page_id=$1 AND resolved_at IS NULL",
						old.ID).Scan(&unresolved))
					require.EqualValues(t, 1, unresolved)
					page, err := repo.GetBySlug(work, "public-two", old.Slug)
					require.Nil(t, page)
					require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
				}
			})
		}
	})
}
