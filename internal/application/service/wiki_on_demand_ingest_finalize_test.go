package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type onDemandTestKBService struct {
	durableFinalizeKB
	tenantID uint64
}

func (s *onDemandTestKBService) GetKnowledgeBaseByIDOnly(
	_ context.Context, id string,
) (*types.KnowledgeBase, error) {
	return &types.KnowledgeBase{
		ID: id, TenantID: s.tenantID, SummaryModelID: s.model,
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
	}, nil
}

type onDemandTestChatModel struct {
	mvpUnavailableIndexModel
	mu            sync.Mutex
	prompts       []string
	forbiddenHits []string
	forbidden     []string
	rewriteInput  string
	rewriteOutput string
	beforeRewrite func(context.Context, string) error
}

func (m *onDemandTestChatModel) GetModelID() string { return "test-wiki-model" }

func (m *onDemandTestChatModel) Chat(
	ctx context.Context, messages []chat.Message, _ *chat.ChatOptions,
) (*types.ChatResponse, error) {
	var joined strings.Builder
	for _, msg := range messages {
		joined.WriteString(msg.Content)
		joined.WriteByte('\n')
	}
	prompt := joined.String()
	m.mu.Lock()
	m.prompts = append(m.prompts, prompt)
	for _, secret := range m.forbidden {
		if strings.Contains(prompt, secret) {
			m.forbiddenHits = append(m.forbiddenHits, secret)
		}
	}
	m.mu.Unlock()

	switch {
	case strings.Contains(prompt, "You are organizing a wiki knowledge base into a navigation directory."):
		return &types.ChatResponse{
			Content:      `{"assignments":[{"slug":"concept/unsealed-collision","path":["Policy"]}]}`,
			FinishReason: "stop",
		}, nil
	case strings.Contains(prompt, "You are a knowledge extraction system."):
		return &types.ChatResponse{
			Content: `{"entities":[],"concepts":[{"name":"Unsealed Collision",` +
				`"slug":"concept/unsealed-collision","aliases":[],` +
				`"description":"Verified concept description","details":"Verified concept details"}]}`,
			FinishReason: "stop",
		}, nil
	case strings.Contains(prompt, "You are a strict deduplication system."):
		return &types.ChatResponse{Content: `{"merges":{}}`, FinishReason: "stop"}, nil
	case strings.Contains(prompt, "You are a precise citation system."):
		return &types.ChatResponse{
			Content:      `{"citations":{"concept/unsealed-collision":["c000"]},"new_slugs":[]}`,
			FinishReason: "stop",
		}, nil
	case strings.Contains(prompt, "create a structured wiki summary page in Markdown format."):
		return &types.ChatResponse{
			Content: "SUMMARY: Verified finalizing document summary.\n\n# Verified Document\n\n" +
				"Covers [[concept/unsealed-collision|Unsealed Collision]].",
			FinishReason: "stop",
		}, nil
	case strings.Contains(prompt, "wiki knowledge base index page") ||
		strings.Contains(prompt, "introduction section of a wiki index page"):
		return &types.ChatResponse{
			Content:      "# Wiki Index\n\nVerified index introduction from current documents.",
			FinishReason: "stop",
		}, nil
	default:
		if m.beforeRewrite != nil {
			if err := m.beforeRewrite(ctx, prompt); err != nil {
				return nil, err
			}
		}
		content := "# Unsealed Collision\n\nFreshly synthesized from verified current document content."
		if m.rewriteInput != "" && strings.Contains(prompt, "<existing_page_content>") &&
			strings.Contains(prompt, m.rewriteInput) {
			content = m.rewriteOutput
		}
		return &types.ChatResponse{
			Content:      content,
			FinishReason: "stop",
		}, nil
	}
}

func TestWikiOnDemandOverCapIngestToFinalizeCompletesDocument(t *testing.T) {
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	restore := repository.SetWikiGenerationEagerPageLimitForTest(4)
	t.Cleanup(restore)

	f := prepareWikiSelectionFixture(t)
	if os.Getenv("REQUIRE_WIKI_ON_DEMAND_POSTGRES") == "1" {
		require.Equal(t, "postgres", f.DB.Name(), "REQUIRE_WIKI_ON_DEMAND_POSTGRES=1 must run against real PostgreSQL")
	}
	db := types.EnableLegacyReadGuards(f.DB)
	if db.Name() != "postgres" {
		require.NoError(t, db.AutoMigrate(&types.WikiPageRevision{}, &types.TaskDeadLetter{}))
	}
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	// Seed one disabled/revoked doc, one finalizing doc (72-doc scenario), and a second finalizing doc
	// that will later trigger a second batch touching the replaced slug to prove zero alias carryover into LLM prompts.
	addWikiSelectionDocument(t, db, "doc-revoked-svc", "web", "completed", "enabled")
	addWikiSelectionDocument(t, db, "doc-finalizing-72", "web", "finalizing", "enabled")
	addWikiSelectionDocument(t, db, "doc-finalizing-second", "web", "finalizing", "enabled")
	for _, id := range []string{"doc-finalizing-72", "doc-finalizing-second"} {
		require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", id).Updates(map[string]any{
			"pending_subtasks_count": 1,
			"summary_status":         types.SummaryStatusCompleted,
		}).Error)
	}
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", "doc-finalizing-72").Update(
		"content",
		"This is a verified finalizing policy document explaining Unsealed Collision rules "+
			"and operational procedures in sufficient detail for Wiki extraction.",
	).Error)
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", "doc-finalizing-second").Update(
		"content",
		"This second verified finalizing document updates Unsealed Collision with newly "+
			"published operational details for batch two verification.",
	).Error)

	// Seed valid pages with per-source traced seals, then tamper one and disable doc-revoked-svc.
	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	for _, entry := range []struct {
		source string
		page   *types.WikiPage
	}{
		{
			source: "public-two-doc",
			page: &types.WikiPage{
				ID: "svc-valid", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/valid-svc", Title: "Valid Svc", PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished, Content: "VERIFIED_SVC_BODY", Summary: "Valid",
				Version: 1, SourceRefs: types.StringArray{"public-two-doc"},
				LastEditSource: types.WikiEditSourcePipeline,
			},
		},
		{
			source: "public-two-doc",
			page: &types.WikiPage{
				ID: "svc-tampered", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/tampered-svc", Title: "Tampered Svc", PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished, Content: "BEFORE_TAMPER", Summary: "Tampered",
				Version: 1, SourceRefs: types.StringArray{"public-two-doc"},
				LastEditSource: types.WikiEditSourcePipeline,
			},
		},
		{
			source: "doc-revoked-svc",
			page: &types.WikiPage{
				ID: "svc-revoked", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/revoked-svc", Title: "Revoked Svc", PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished, Content: "REVOKED_SECRET_MUST_NOT_LEAK", Summary: "Revoked",
				Version: 1, SourceRefs: types.StringArray{"doc-revoked-svc"},
				LastEditSource: types.WikiEditSourcePipeline,
			},
		},
	} {
		tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, entry.source)
		require.NoError(t, repo.Create(tracedSeed, entry.page))
	}
	var oldTamperedSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='svc-tampered'").Take(&oldTamperedSeal).Error)
	require.NoError(t, db.Exec(
		"UPDATE wiki_pages SET content='TAMPERED_SECRET_MUST_NOT_LEAK' WHERE id='svc-tampered'",
	).Error)
	require.NoError(t, db.Create(&oldTamperedSeal).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).
		Where("id='doc-revoked-svc'").Update("enable_status", "disabled").Error)

	// Insert unsealed historical pages (with sensitive historical aliases & metadata)
	// plus an unsealed index and a soft-deleted page so active pages > 4.
	// On PostgreSQL, colliding page is published so retainWikiPublishedSnapshot + draft
	// publication are exercised end-to-end; on SQLite (where published snapshots are
	// PG-only), seed the colliding row as draft while keeping the rest published.
	collisionStatus := types.WikiPageStatusDraft
	if db.Name() == "postgres" {
		collisionStatus = types.WikiPageStatusPublished
	}
	now := time.Now().UTC()
	for _, row := range []struct{ id, slug, title, ptype, status, content, aliases, meta string }{
		{
			"svc-unsealed-collision", "concept/unsealed-collision", "Unsealed Collision",
			types.WikiPageTypeConcept, collisionStatus,
			"UNSEALED_SECRET_BODY_MUST_NOT_LEAK",
			`["UNSEALED_HIST_ALIAS_MUST_NOT_LEAK"]`,
			`{"malicious_old_meta":"UNSEALED_HIST_META_MUST_NOT_LEAK"}`,
		},
		{
			"svc-unsealed-extra", "concept/unsealed-extra", "Unsealed Extra",
			types.WikiPageTypeConcept, types.WikiPageStatusPublished,
			"UNSEALED_EXTRA_SECRET_MUST_NOT_LEAK",
			`["UNSEALED_EXTRA_ALIAS_MUST_NOT_LEAK"]`,
			`{"malicious_extra":"UNSEALED_EXTRA_META_MUST_NOT_LEAK"}`,
		},
		{
			"svc-old-index", "index", "Old Index",
			types.WikiPageTypeIndex, types.WikiPageStatusPublished,
			"UNSEALED_INDEX_SECRET_MUST_NOT_LEAK",
			`["UNSEALED_INDEX_ALIAS_MUST_NOT_LEAK"]`,
			`{"malicious_index":"UNSEALED_INDEX_META_MUST_NOT_LEAK"}`,
		},
	} {
		require.NoError(t, db.Exec(
			`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
				`content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at) `+
				`VALUES(?,1,'public-two',?,?,?,?,?,?,?,?,?,1,'pipeline',?,?)`,
			row.id, row.slug, row.title, row.ptype, row.status,
			row.content, "old summary", row.aliases, row.meta, `["public-two-doc"]`, now, now,
		).Error)
	}
	require.NoError(t, db.Exec(
		`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,`+
			`content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at) `+
			`VALUES('svc-soft-deleted',1,'public-two','concept/soft-deleted','Soft Deleted',`+
			`'concept','published','SOFT_DELETED_SECRET_MUST_NOT_LEAK','s','["public-two-doc"]',`+
			`1,'pipeline',?,?,?)`,
		now, now, now,
	).Error)

	// Enqueue the pending wiki:ingest op for doc-finalizing-72.
	pendingRepo := repository.NewTaskPendingOpsRepository(db)
	opPayload, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "doc-finalizing-72", Language: "zh-CN", Attempt: 1,
	})
	require.NoError(t, err)
	require.NoError(t, pendingRepo.Enqueue(ctx, &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "doc-finalizing-72", Payload: opPayload, EnqueuedAt: now,
	}))

	// Observe SQL to assert ZERO full-KB `wiki_pages.id IN (...)` clauses occur during ingest & finalize.
	var sawFullIDIn bool
	observer := "test:svc_on_demand_no_id_in"
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(observer, func(tx *gorm.DB) {
		sqlText := tx.Statement.SQL.String()
		if strings.Contains(sqlText, "wiki_pages") && strings.Contains(strings.ToLower(sqlText), ".id in (") {
			sawFullIDIn = true
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(observer)) })

	chatModel := &onDemandTestChatModel{
		forbidden: []string{
			"UNSEALED_SECRET_BODY_MUST_NOT_LEAK",
			"UNSEALED_HIST_ALIAS_MUST_NOT_LEAK",
			"UNSEALED_HIST_META_MUST_NOT_LEAK",
			"UNSEALED_EXTRA_SECRET_MUST_NOT_LEAK",
			"UNSEALED_EXTRA_ALIAS_MUST_NOT_LEAK",
			"UNSEALED_EXTRA_META_MUST_NOT_LEAK",
			"UNSEALED_INDEX_SECRET_MUST_NOT_LEAK",
			"UNSEALED_INDEX_ALIAS_MUST_NOT_LEAK",
			"UNSEALED_INDEX_META_MUST_NOT_LEAK",
			"TAMPERED_SECRET_MUST_NOT_LEAK",
			"REVOKED_SECRET_MUST_NOT_LEAK",
			"SOFT_DELETED_SECRET_MUST_NOT_LEAK",
		},
	}
	taskQueue := &wikiGuardTaskQueue{}
	knowledgeRepo := repository.NewKnowledgeRepository(db)
	chunkRepo := repository.NewChunkRepository(db)
	kbSvc := &onDemandTestKBService{
		durableFinalizeKB: durableFinalizeKB{model: "test-wiki-model"},
		tenantID:          1,
	}
	svc := &wikiIngestService{
		wikiService: &wikiPageService{repo: repo, kbService: kbSvc},
		kbService:   kbSvc,
		knowledgeSvc: &knowledgeService{
			repo:   knowledgeRepo,
			config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
		},
		knowledgeRepo:  knowledgeRepo,
		chunkRepo:      chunkRepo,
		modelService:   &durableFinalizeModels{model: chatModel},
		task:           taskQueue,
		pendingRepo:    pendingRepo,
		deadLetterRepo: repository.NewTaskDeadLetterRepository(db),
	}

	// 1. Run real ProcessWikiIngest on over-cap KB.
	ingestPayload, err := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two", Language: "zh-CN"})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, ingestPayload)))

	// Verify doc-finalizing-72 naturally transitioned to completed with pending_subtasks_count=0.
	var doc types.Knowledge
	require.NoError(t, db.Where("id='doc-finalizing-72'").Take(&doc).Error)
	require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
	require.Equal(t, 0, doc.PendingSubtasksCount)

	ingestRemaining, err := pendingRepo.PendingCount(ctx, wikiTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, ingestRemaining)
	var deadLetters int64
	require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&deadLetters).Error)
	require.Zero(t, deadLetters)

	// Verify summary page exists, is published, and carries a valid wiki_mcp_provenance seal.
	var summaryPage types.WikiPage
	require.NoError(t, db.Where(
		"knowledge_base_id='public-two' AND slug='summary/doc-finalizing-72'",
	).Take(&summaryPage).Error)
	require.Equal(t, types.WikiPageStatusPublished, summaryPage.Status)
	var summarySeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", summaryPage.ID).Take(&summarySeal).Error)

	// Verify colliding unsealed concept page was replaced with old body & aliases preserved in wiki_page_revisions,
	// AND ZERO unverified historical aliases/metadata inherited into the newly sealed row!
	var replacedPage types.WikiPage
	require.NoError(t, db.Where("id='svc-unsealed-collision'").Take(&replacedPage).Error)
	require.Equal(t, 2, replacedPage.Version)
	require.NotContains(t, []string(replacedPage.Aliases), "UNSEALED_HIST_ALIAS_MUST_NOT_LEAK")
	require.NotContains(t, string(replacedPage.PageMetadata), "UNSEALED_HIST_META_MUST_NOT_LEAK")
	var rev types.WikiPageRevision
	require.NoError(t, db.Where("page_id='svc-unsealed-collision' AND version=1").Take(&rev).Error)
	require.Equal(t, "UNSEALED_SECRET_BODY_MUST_NOT_LEAK", rev.Content)
	require.Contains(t, []string(rev.Aliases), "UNSEALED_HIST_ALIAS_MUST_NOT_LEAK")

	// 1b. Run a SECOND ingest batch touching concept/unsealed-collision (now readable!) to prove
	// historical aliases/metadata never enter subsequent LLM prompts (PageAliases).
	opPayload2, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "doc-finalizing-second", Language: "zh-CN", Attempt: 1,
	})
	require.NoError(t, err)
	require.NoError(t, pendingRepo.Enqueue(ctx, &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "doc-finalizing-second", Payload: opPayload2, EnqueuedAt: time.Now().UTC(),
	}))
	require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, ingestPayload)))
	var doc2 types.Knowledge
	require.NoError(t, db.Where("id='doc-finalizing-second'").Take(&doc2).Error)
	require.Equal(t, types.ParseStatusCompleted, doc2.ParseStatus)
	require.Equal(t, 0, doc2.PendingSubtasksCount)

	// 2. Run real ProcessWikiFinalize on the queued finalize rows for the same over-cap KB.
	finalizePending, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Positive(t, finalizePending)

	require.NoError(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, ingestPayload)))
	finalizeRemaining, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, finalizeRemaining)

	// Verify index page was replaced cleanly with its old body retained in wiki_page_revisions,
	// zero historical aliases/metadata inherited, and freshly sealed.
	var newIndex types.WikiPage
	require.NoError(t, db.Where("id='svc-old-index'").Take(&newIndex).Error)
	require.NotContains(t, []string(newIndex.Aliases), "UNSEALED_INDEX_ALIAS_MUST_NOT_LEAK")
	require.NotContains(t, string(newIndex.PageMetadata), "UNSEALED_INDEX_META_MUST_NOT_LEAK")
	var indexRev types.WikiPageRevision
	require.NoError(t, db.Where("page_id='svc-old-index' AND version=1").Take(&indexRev).Error)
	require.Equal(t, "UNSEALED_INDEX_SECRET_MUST_NOT_LEAK", indexRev.Content)
	var indexSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='svc-old-index'").Take(&indexSeal).Error)

	// Verify zero forbidden historical/tampered/revoked/deleted bodies or aliases ever reached the LLM.
	require.Empty(t, chatModel.forbiddenHits,
		fmt.Sprintf("unverified content leaked into LLM prompts: %v", chatModel.forbiddenHits))
	require.False(t, sawFullIDIn,
		"over-cap ingest/finalize must never inject full-KB wiki_pages.id IN (...) clauses")
}

func TestWikiOnDemandOver20000ActivePagesIngestFinalizePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_ON_DEMAND_POSTGRES") == "1" {
			t.Fatal(
				"REQUIRE_WIKI_ON_DEMAND_POSTGRES=1 requires WIKI_SELECTION_NATIVE_TEST=true " +
					"and FEISHU_LEGACY_TEST_DSN",
			)
		}
		t.Skip("real PostgreSQL env not set")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")

	// Uses REAL unmodified 20000 eager cap with 20,033 active pages on real PostgreSQL!
	f := prepareWikiSelectionFixture(t)
	require.Equal(t, "postgres", f.DB.Name())
	db := types.EnableLegacyReadGuards(f.DB)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	addWikiSelectionDocument(t, db, "doc-finalizing-20k", "web", "finalizing", "enabled")
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id='doc-finalizing-20k'").Updates(map[string]any{
		"pending_subtasks_count": 1,
		"summary_status":         types.SummaryStatusCompleted,
	}).Error)
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id='doc-finalizing-20k'").Update(
		"content",
		"This verified production-scale finalizing document defines Unsealed Collision "+
			"specifications for real PostgreSQL over-cap verification.",
	).Error)

	now := time.Now().UTC()
	// Insert 20,031 unsealed pages + 1 colliding unsealed concept + 1 unsealed index = 20,033 active pages!
	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'svc-20k-' || g, 1, 'public-two', 'concept/svc-20k-' || g, 'Page ' || g, 'concept', 'published',
       'BULK_20K_UNSEALED_SECRET', 'bulk', '[]'::json, '{}'::json, '["public-two-doc"]'::json, 1, 'pipeline', ?, ?
FROM generate_series(1, 20031) AS g`, now, now).Error)
	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
VALUES
('svc-20k-collision',1,'public-two','concept/unsealed-collision','Unsealed Collision','concept','published',
 'COLLISION_20K_SECRET','old','["COLLISION_20K_ALIAS_SECRET"]'::json,
 '{"old":"COLLISION_20K_META_SECRET"}'::json,'["public-two-doc"]'::json,1,'pipeline',?,?),
('svc-20k-index',1,'public-two','index','Old Index','index','published',
 'INDEX_20K_SECRET','old','["INDEX_20K_ALIAS_SECRET"]'::json,
 '{"old":"INDEX_20K_META_SECRET"}'::json,'["public-two-doc"]'::json,1,'pipeline',?,?)`,
		now, now, now, now).Error)

	var activeCount int64
	require.NoError(t, db.Raw(
		"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
	).Scan(&activeCount).Error)
	require.EqualValues(t, 20033, activeCount)

	pendingRepo := repository.NewTaskPendingOpsRepository(db)
	opPayload, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "doc-finalizing-20k", Language: "zh-CN", Attempt: 1,
	})
	require.NoError(t, err)
	require.NoError(t, pendingRepo.Enqueue(ctx, &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "doc-finalizing-20k", Payload: opPayload, EnqueuedAt: now,
	}))

	chatModel := &onDemandTestChatModel{
		forbidden: []string{
			"BULK_20K_UNSEALED_SECRET", "COLLISION_20K_SECRET", "COLLISION_20K_ALIAS_SECRET",
			"COLLISION_20K_META_SECRET", "INDEX_20K_SECRET", "INDEX_20K_ALIAS_SECRET", "INDEX_20K_META_SECRET",
		},
	}
	knowledgeRepo := repository.NewKnowledgeRepository(db)
	kbSvc := &onDemandTestKBService{
		durableFinalizeKB: durableFinalizeKB{model: "test-wiki-model"},
		tenantID:          1,
	}
	svc := &wikiIngestService{
		wikiService: &wikiPageService{repo: repo, kbService: kbSvc},
		kbService:   kbSvc,
		knowledgeSvc: &knowledgeService{
			repo:   knowledgeRepo,
			config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
		},
		knowledgeRepo:  knowledgeRepo,
		chunkRepo:      repository.NewChunkRepository(db),
		modelService:   &durableFinalizeModels{model: chatModel},
		task:           &wikiGuardTaskQueue{},
		pendingRepo:    pendingRepo,
		deadLetterRepo: repository.NewTaskDeadLetterRepository(db),
	}

	payload, err := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two", Language: "zh-CN"})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, payload)))

	var doc types.Knowledge
	require.NoError(t, db.Where("id='doc-finalizing-20k'").Take(&doc).Error)
	require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
	require.Equal(t, 0, doc.PendingSubtasksCount)

	var replaced types.WikiPage
	require.NoError(t, db.Where("id='svc-20k-collision'").Take(&replaced).Error)
	require.Equal(t, 2, replaced.Version)
	require.NotContains(t, []string(replaced.Aliases), "COLLISION_20K_ALIAS_SECRET")
	require.NotContains(t, string(replaced.PageMetadata), "COLLISION_20K_META_SECRET")

	require.NoError(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, payload)))
	finalizeRemaining, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, finalizeRemaining)
	require.Empty(t, chatModel.forbiddenHits)
}

func TestWikiEagerEWEB5949TwoBatchIngestFinalizePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_ON_DEMAND_POSTGRES") == "1" {
			t.Fatal(
				"REQUIRE_WIKI_ON_DEMAND_POSTGRES=1 requires WIKI_SELECTION_NATIVE_TEST=true " +
					"and FEISHU_LEGACY_TEST_DSN",
			)
		}
		t.Skip("real PostgreSQL env not set")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	const batch2Source = "EWEB batch two verified document updating Unsealed Collision with newly " +
		"published operational guidance for second-batch PageAliases verification."
	const batch2Rewrite = "# Unsealed Collision\n\nFreshly synthesized from verified current document content.\n\n" +
		"Batch two verified operational guidance is now incorporated."

	// Uses REAL unmodified 20,000 eager cap with EWEB shape:
	// 5,949 active pages + 15,000 soft-deleted/isolated rows = 20,949 total rows!
	f := prepareWikiSelectionFixture(t)
	require.Equal(t, "postgres", f.DB.Name())
	db := types.EnableLegacyReadGuards(f.DB)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)

	addWikiSelectionDocument(t, db, "doc-eweb-revoked", "web", "completed", "enabled")
	addWikiSelectionDocument(t, db, "doc-eweb-batch1", "web", "finalizing", "enabled")
	addWikiSelectionDocument(t, db, "doc-eweb-batch2", "web", "finalizing", "enabled")
	for _, id := range []string{"doc-eweb-batch1", "doc-eweb-batch2"} {
		require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", id).Updates(map[string]any{
			"pending_subtasks_count": 1,
			"summary_status":         types.SummaryStatusCompleted,
		}).Error)
	}
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id='doc-eweb-batch1'").Update(
		"content",
		"EWEB batch one verified policy document explaining Unsealed Collision rules "+
			"and operational procedures in detail for eager Wiki extraction.",
	).Error)
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id='doc-eweb-batch2'").Update(
		"content",
		batch2Source,
	).Error)

	// Seed valid, tampered, and revoked sealed pages before populating bulk EWEB rows.
	seedCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	for _, entry := range []struct {
		source string
		page   *types.WikiPage
	}{
		{
			source: "public-two-doc",
			page: &types.WikiPage{
				ID: "eweb-svc-valid", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/eweb-svc-valid", Title: "EWEB Valid",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "EWEB_VALID_BODY", Summary: "Valid", Version: 1,
				SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
			},
		},
		{
			source: "public-two-doc",
			page: &types.WikiPage{
				ID: "eweb-svc-tampered", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/eweb-svc-tampered", Title: "EWEB Tampered",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "BEFORE_TAMPER", Summary: "Tampered", Version: 1,
				SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
			},
		},
		{
			source: "doc-eweb-revoked",
			page: &types.WikiPage{
				ID: "eweb-svc-revoked", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/eweb-svc-revoked", Title: "EWEB Revoked",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Content: "EWEB_REVOKED_BODY_SECRET", Summary: "Revoked", Version: 1,
				SourceRefs: types.StringArray{"doc-eweb-revoked"}, LastEditSource: types.WikiEditSourcePipeline,
			},
		},
	} {
		tracedSeed, _ := repository.StartWikiInputTrace(seedCtx, entry.source)
		require.NoError(t, repo.Create(tracedSeed, entry.page))
	}
	var oldTamperedSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='eweb-svc-tampered'").Take(&oldTamperedSeal).Error)
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET content='EWEB_TAMPERED_BODY_SECRET', `+
			`aliases='["EWEB_TAMPERED_ALIAS_SECRET"]'::json, `+
			`page_metadata='{"old":"EWEB_TAMPERED_META_SECRET"}'::json `+
			`WHERE id='eweb-svc-tampered'`,
	).Error)
	require.NoError(t, db.Create(&oldTamperedSeal).Error)
	require.NoError(t, db.Exec(
		`UPDATE wiki_pages SET aliases='["EWEB_REVOKED_ALIAS_SECRET"]'::json, `+
			`page_metadata='{"old":"EWEB_REVOKED_META_SECRET"}'::json `+
			`WHERE id='eweb-svc-revoked'`,
	).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).
		Where("id='doc-eweb-revoked'").Update("enable_status", "disabled").Error)

	// 3 seeded + 2 colliding (concept + index) + 5,944 bulk = 5,949 active rows,
	// plus 15,000 soft-deleted/isolated rows = 20,949 total rows.
	now := time.Now().UTC()
	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
VALUES
('eweb-svc-collision',1,'public-two','concept/unsealed-collision','Unsealed Collision','concept','published',
 'EWEB_COLLISION_BODY_SECRET','old','["EWEB_UNSEALED_ALIAS_SECRET"]'::json,
 '{"old":"EWEB_UNSEALED_META_SECRET"}'::json,'["public-two-doc"]'::json,1,'pipeline',?,?),
('eweb-svc-index',1,'public-two','index','Old Index','index','published',
 'EWEB_INDEX_BODY_SECRET','old','["EWEB_INDEX_ALIAS_SECRET"]'::json,
 '{"old":"EWEB_INDEX_META_SECRET"}'::json,'["public-two-doc"]'::json,1,'pipeline',?,?)`,
		now, now, now, now).Error)

	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
SELECT 'eweb-svc-bulk-' || g, 1, 'public-two', 'concept/eweb-svc-bulk-' || g, 'EWEB Page ' || g, 'concept', 'published',
       'EWEB_BULK_BODY_SECRET', 'bulk', '[]'::json, '{}'::json, '["public-two-doc"]'::json, 1, 'pipeline', ?, ?
FROM generate_series(1, 5944) AS g`, now, now).Error)

	require.NoError(t, db.Exec(`
INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at,deleted_at)
SELECT 'eweb-svc-del-' || g, 1, 'public-two', 'isolated/eweb-svc-del-' || g, 'Deleted ' || g, 'concept', 'published',
       'EWEB_SOFT_DELETED_SECRET', 'del', '["EWEB_DEL_ALIAS_SECRET"]'::json,
       '{"old":"EWEB_DEL_META_SECRET"}'::json, '["public-two-doc"]'::json, 1, 'pipeline', ?, ?, ?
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

	pendingRepo := repository.NewTaskPendingOpsRepository(db)
	earlyBacklinkMiss := make(chan struct{})
	var observedEarlyMiss sync.Once
	require.NoError(
		t,
		db.Callback().Query().After("gorm:query").Register("test:eweb_early_backlink", func(tx *gorm.DB) {
			if tx.Statement == nil || !errors.Is(tx.Error, gorm.ErrRecordNotFound) ||
				!strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE") {
				return
			}
			for _, value := range tx.Statement.Vars {
				if slug, ok := value.(string); ok && slug == "concept/unsealed-collision" {
					observedEarlyMiss.Do(func() { close(earlyBacklinkMiss) })
				}
			}
		}),
	)
	chatModel := &onDemandTestChatModel{
		// Only a real Batch 2 page rewrite should change the deterministic body.
		// Identical bodies correctly persist source metadata without a version bump.
		rewriteInput:  batch2Source,
		rewriteOutput: batch2Rewrite,
		beforeRewrite: func(ctx context.Context, prompt string) error {
			if !strings.Contains(prompt, "<slug>concept/unsealed-collision</slug>") ||
				!strings.Contains(prompt, "EWEB batch one verified policy document") ||
				strings.Contains(prompt, batch2Source) {
				return nil
			}
			// Hold the target's first rewrite until the sibling summary has
			// tried its backlink while that target is outside the verified IDs.
			select {
			case <-earlyBacklinkMiss:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("synthetic summary-first backlink order was not reached")
			}
		},
		forbidden: []string{
			"EWEB_COLLISION_BODY_SECRET", "EWEB_UNSEALED_ALIAS_SECRET", "EWEB_UNSEALED_META_SECRET",
			"EWEB_INDEX_BODY_SECRET", "EWEB_INDEX_ALIAS_SECRET", "EWEB_INDEX_META_SECRET",
			"EWEB_TAMPERED_BODY_SECRET", "EWEB_TAMPERED_ALIAS_SECRET", "EWEB_TAMPERED_META_SECRET",
			"EWEB_REVOKED_BODY_SECRET", "EWEB_REVOKED_ALIAS_SECRET", "EWEB_REVOKED_META_SECRET",
			"EWEB_BULK_BODY_SECRET", "EWEB_SOFT_DELETED_SECRET", "EWEB_DEL_ALIAS_SECRET", "EWEB_DEL_META_SECRET",
		},
	}
	knowledgeRepo := repository.NewKnowledgeRepository(db)
	kbSvc := &onDemandTestKBService{
		durableFinalizeKB: durableFinalizeKB{model: "test-wiki-model"},
		tenantID:          1,
	}
	svc := &wikiIngestService{
		wikiService: &wikiPageService{repo: repo, kbService: kbSvc},
		kbService:   kbSvc,
		knowledgeSvc: &knowledgeService{
			repo:   knowledgeRepo,
			config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
		},
		knowledgeRepo:  knowledgeRepo,
		chunkRepo:      repository.NewChunkRepository(db),
		modelService:   &durableFinalizeModels{model: chatModel},
		task:           &wikiGuardTaskQueue{},
		pendingRepo:    pendingRepo,
		deadLetterRepo: repository.NewTaskDeadLetterRepository(db),
	}

	// Batch 1: eager scan (5,949 active <= 20,000), replaces colliding unsealed concept page cleanly.
	op1, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "doc-eweb-batch1", Language: "zh-CN", Attempt: 1,
	})
	require.NoError(t, err)
	require.NoError(t, pendingRepo.Enqueue(ctx, &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "doc-eweb-batch1", Payload: op1, EnqueuedAt: now,
	}))
	payload, err := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two", Language: "zh-CN"})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, payload)))

	var doc1 types.Knowledge
	require.NoError(t, db.Where("id='doc-eweb-batch1'").Take(&doc1).Error)
	require.Equal(t, types.ParseStatusCompleted, doc1.ParseStatus)
	require.Equal(t, 0, doc1.PendingSubtasksCount)

	var replaced1 types.WikiPage
	require.NoError(t, db.Where("id='eweb-svc-collision'").Take(&replaced1).Error)
	require.Equal(t, 2, replaced1.Version)
	require.Contains(t, replaced1.SourceKnowledgeIDs(), "doc-eweb-batch1")
	require.Equal(t, types.WikiPageStatusPublished, replaced1.Status)
	require.Empty(t, replaced1.Aliases, "eager Batch 1 must not inherit unsealed historical aliases")
	require.NotContains(t, []string(replaced1.InLinks), "summary/doc-eweb-batch1",
		"the forced early attempt must leave the retained edge missing before finalize")
	require.NotContains(t, string(replaced1.PageMetadata), "EWEB_UNSEALED_META_SECRET")
	var seal1 repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='eweb-svc-collision'").Take(&seal1).Error)
	var rev1 types.WikiPageRevision
	require.NoError(t, db.Where("page_id='eweb-svc-collision' AND version=1").Take(&rev1).Error)
	require.Equal(t, "EWEB_COLLISION_BODY_SECRET", rev1.Content)
	require.Contains(t, []string(rev1.Aliases), "EWEB_UNSEALED_ALIAS_SECRET")

	batch1PromptCount := len(chatModel.prompts)

	// Batch 2: re-reads the now-sealed concept/unsealed-collision page and feeds PageAliases into LLM prompt.
	op2, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "doc-eweb-batch2", Language: "zh-CN", Attempt: 1,
	})
	require.NoError(t, err)
	require.NoError(t, pendingRepo.Enqueue(ctx, &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "doc-eweb-batch2", Payload: op2, EnqueuedAt: time.Now().UTC(),
	}))
	require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, payload)))

	var doc2 types.Knowledge
	require.NoError(t, db.Where("id='doc-eweb-batch2'").Take(&doc2).Error)
	require.Equal(t, types.ParseStatusCompleted, doc2.ParseStatus)
	require.Equal(t, 0, doc2.PendingSubtasksCount)

	ingestRemaining, err := pendingRepo.PendingCount(ctx, wikiTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, ingestRemaining)

	// Prove Batch 2 actually re-read the replaced page from Batch 1 when assembling the modify prompt.
	sawBatch2ModifyPrompt := false
	for _, prompt := range chatModel.prompts[batch1PromptCount:] {
		if strings.Contains(prompt, "<existing_page_content>") && strings.Contains(prompt, batch2Source) &&
			strings.Contains(prompt, "Freshly synthesized from verified current document content.") {
			sawBatch2ModifyPrompt = true
		}
	}
	require.True(t, sawBatch2ModifyPrompt, "Batch 2 must re-read the Batch 1 replaced page")

	var replaced2 types.WikiPage
	require.NoError(t, db.Where("id='eweb-svc-collision'").Take(&replaced2).Error)
	require.GreaterOrEqual(t, replaced2.Version, 3)
	require.Equal(t, batch2Rewrite, replaced2.Content)
	require.NotEqual(t, replaced1.Content, replaced2.Content)
	require.Contains(t, replaced2.SourceKnowledgeIDs(), "doc-eweb-batch1")
	require.Contains(t, replaced2.SourceKnowledgeIDs(), "doc-eweb-batch2")
	require.Empty(t, replaced2.Aliases)
	require.NotContains(t, string(replaced2.PageMetadata), "EWEB_UNSEALED_META_SECRET")
	var seal2 repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='eweb-svc-collision'").Take(&seal2).Error)
	require.NotEqual(t, seal1.PageSHA256, seal2.PageSHA256, "the new body needs its own current seal")
	var sources2 map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal2.SourceVersions), &sources2))
	require.NotEmpty(t, sources2["doc-eweb-batch1"])
	require.NotEmpty(t, sources2["doc-eweb-batch2"])
	var rev2 types.WikiPageRevision
	require.NoError(t, db.Where("page_id='eweb-svc-collision' AND version=2").Take(&rev2).Error)
	require.Equal(t, replaced1.Content, rev2.Content)

	// Finalize: replaces old unsealed index cleanly, rebuilds links, and drains pending finalize ops to 0.
	finalizePending, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Positive(t, finalizePending)
	repairFailure := errors.New("synthetic backlink repair write failure")
	var failRepair atomic.Bool
	failRepair.Store(true)
	require.NoError(
		t,
		db.Callback().Update().Before("gorm:update").Register("test:eweb_repair_failure", func(tx *gorm.DB) {
			page, ok := tx.Statement.Model.(*types.WikiPage)
			if !ok || page.ID != "eweb-svc-collision" || !failRepair.Load() {
				return
			}
			updates, ok := tx.Statement.Dest.(map[string]interface{})
			if !ok {
				return
			}
			incoming, ok := updates["in_links"].(types.StringArray)
			if ok && containsString(incoming, "summary/doc-eweb-batch1") {
				_ = tx.AddError(repairFailure)
			}
		}),
	)
	require.ErrorIs(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, payload)), repairFailure)
	afterFailure, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Equal(t, finalizePending, afterFailure, "a failed repair must retain the original durable lane")
	require.NoError(t, db.Where("id='eweb-svc-collision'").Take(&replaced2).Error)
	require.NotContains(t, []string(replaced2.InLinks), "summary/doc-eweb-batch1")
	require.Contains(t, []string(replaced2.InLinks), "summary/doc-eweb-batch2")
	failRepair.Store(false)
	require.NoError(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, payload)))
	finalizeRemaining, err := pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, finalizeRemaining)

	var deadLetters int64
	require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&deadLetters).Error)
	require.Zero(t, deadLetters)

	var newIndex types.WikiPage
	require.NoError(t, db.Where("id='eweb-svc-index'").Take(&newIndex).Error)
	require.Equal(t, types.WikiPageStatusPublished, newIndex.Status)
	require.NotEmpty(t, newIndex.Content)
	require.NotContains(t, []string(newIndex.Aliases), "EWEB_INDEX_ALIAS_SECRET")
	require.NotContains(t, string(newIndex.PageMetadata), "EWEB_INDEX_META_SECRET")
	var indexRev types.WikiPageRevision
	require.NoError(t, db.Where("page_id='eweb-svc-index' AND version=1").Take(&indexRev).Error)
	require.Equal(t, "EWEB_INDEX_BODY_SECRET", indexRev.Content)
	var indexSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='eweb-svc-index'").Take(&indexSeal).Error)

	// Verify links and backlinks are populated and usable after finalize.
	var summary1 types.WikiPage
	require.NoError(t, db.Where(
		"knowledge_base_id='public-two' AND slug='summary/doc-eweb-batch1'",
	).Take(&summary1).Error)
	require.Contains(t, []string(summary1.OutLinks), "concept/unsealed-collision")
	require.NoError(t, db.Where("id='eweb-svc-collision'").Take(&replaced2).Error)
	require.Contains(t, []string(replaced2.InLinks), "summary/doc-eweb-batch1")
	require.Contains(t, []string(replaced2.InLinks), "summary/doc-eweb-batch2")
	var summary2 types.WikiPage
	require.NoError(
		t,
		db.Where("knowledge_base_id='public-two' AND slug='summary/doc-eweb-batch2'").Take(&summary2).Error,
	)
	require.Contains(t, []string(summary2.OutLinks), "concept/unsealed-collision")
	var finalSeal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id='eweb-svc-collision'").Take(&finalSeal).Error)
	require.Equal(t, seal2, finalSeal, "incoming-link repair must preserve the current body/source seal")
	beforeDuplicate := replaced2
	require.NoError(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, payload)))
	require.NoError(t, db.Where("id='eweb-svc-collision'").Take(&replaced2).Error)
	require.Equal(t, beforeDuplicate, replaced2, "duplicate finalize must not rewrite the completed target")

	// Verify no pages were deleted (5,949 original active + 2 new summaries = 5,951 active).
	var finalActive int64
	require.NoError(t, db.Raw(
		"SELECT COUNT(*) FROM wiki_pages WHERE knowledge_base_id='public-two' AND deleted_at IS NULL",
	).Scan(&finalActive).Error)
	require.EqualValues(t, 5951, finalActive)

	require.Empty(t, chatModel.forbiddenHits,
		fmt.Sprintf("unverified content or historical aliases/metadata leaked: %v", chatModel.forbiddenHits))
}
