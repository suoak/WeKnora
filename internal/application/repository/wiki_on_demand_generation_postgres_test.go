package repository_test

import (
	"context"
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
	guarded, err := types.EnableAssetLifecycleGuards(db)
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
