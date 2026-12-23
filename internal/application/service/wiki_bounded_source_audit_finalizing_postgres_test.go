package service

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// A shared index seal may include finalizing contributors. The bounded audit
// accepts one only after the exact generation proof plus complete current
// ready evidence, never from parse_status alone and never as a state write.
func TestWikiBoundedSourceFinalizingIndexCoContributorPostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_BOUNDED_SOURCE_POSTGRES") == "1" {
			t.Fatal("bounded source audit regression requires isolated PostgreSQL")
		}
		t.Skip("isolated PostgreSQL not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, err)
	require.Equal(t, "postgres", db.Name())
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)

	kb, source, coSource := "bounded-audit-kb", "bounded-audit-source", "bounded-audit-finalizing-co"
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
	var anchor types.KnowledgeBase
	require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
	anchor.ID, anchor.Name = kb, kb
	require.NoError(t, db.Create(&anchor).Error)
	now := time.Now().UTC()
	addDoc := func(id string, parseStatus string, chunkMutate func(*types.Chunk)) {
		var doc types.Knowledge
		require.NoError(t, db.Where("id='public-two-doc'").Take(&doc).Error)
		doc.ID, doc.KnowledgeBaseID, doc.Channel = id, kb, "web"
		doc.ParseStatus, doc.EnableStatus = parseStatus, "enabled"
		doc.PendingSubtasksCount, doc.SummaryStatus = 0, types.SummaryStatusCompleted
		if parseStatus == types.ParseStatusFinalizing {
			doc.PendingSubtasksCount = 1
		}
		require.NoError(t, db.Create(&doc).Error)
		chunk := &types.Chunk{
			ID: id + "-chunk", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content: "Verified current operational document explaining bounded audit provenance rules " +
				"and exact index co-contributor evidence for this isolated regression.",
			ChunkType: "text", IsEnabled: true, IndexStatus: "ready",
		}
		if chunkMutate != nil {
			chunkMutate(chunk)
		}
		require.NoError(t, db.Create(chunk).Error)
		require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,?,?,?::jsonb,0,?)`,
			kb, id, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, now).Error)
	}
	addDoc(source, types.ParseStatusFinalizing, nil)
	addDoc(coSource, types.ParseStatusFinalizing, nil)

	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, source, coSource)
	index := &types.WikiPage{
		ID: "bounded-audit-index", TenantID: 1, KnowledgeBaseID: kb, Slug: "index", Title: "Index",
		PageType: types.WikiPageTypeIndex, Status: types.WikiPageStatusPublished,
		Content: "Bounded audit synthetic index introduction with verified current pages.",
		Summary: "Bounded audit synthetic index summary.", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(genCtx, index))
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", index.ID).Take(&seal).Error)
	var sourceVersions map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &sourceVersions))
	require.Contains(t, sourceVersions, source)
	require.Contains(t, sourceVersions, coSource)

	require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
	blockRow := struct {
		ID      int64
		Payload []byte
	}{}
	require.NoError(t, db.Raw(`SELECT id,payload FROM task_pending_ops
 WHERE scope='wiki_processing_state' AND scope_id=? AND task_type='wiki:state'`, kb).Scan(&blockRow).Error)
	var block repository.WikiProcessingBlock
	require.NoError(t, json.Unmarshal(blockRow.Payload, &block))
	block.RetryAfter = now.Add(-time.Minute)
	payload, err := json.Marshal(block)
	require.NoError(t, err)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", blockRow.ID).
		Update("payload", json.RawMessage(payload)).Error)

	audit, err := repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.NoError(t, err, "finalizing index co-contributor with complete current evidence must be audited")
	require.Equal(t, "source-v1", audit.Scope)
	require.Contains(t, audit.SourceVersions, source)
	require.Contains(t, audit.SourceVersions, coSource)
	var indexRow *repository.WikiRecoveryPageAudit
	for i := range audit.Pages {
		if audit.Pages[i].Slug == "index" {
			indexRow = &audit.Pages[i]
		}
	}
	require.NotNil(t, indexRow)
	require.True(t, indexRow.GenerationValid)
	require.GreaterOrEqual(t, indexRow.ProofSourceSize, 2)

	// A partial image document is never admitted by status alone: removing the
	// paired OCR chunk from the finalizing co-contributor must fail closed.
	require.NoError(t, db.Model(&types.Chunk{}).
		Where("knowledge_id=? AND chunk_type='text'", coSource).
		Updates(map[string]any{"chunk_type": "image_caption"}).Error)
	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bounded source co-contributor readiness unavailable")

	// A disabled co-contributor also fails closed, never becomes eligible by a
	// finalizing flag. Use a fresh searchable chunk and disable its enable_status.
	require.NoError(t, db.Model(&types.Chunk{}).
		Where("knowledge_id=? AND chunk_type='image_caption'", coSource).
		Updates(map[string]any{"chunk_type": "text"}).Error)
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", coSource).
		Update("enable_status", "disabled").Error)
	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.True(t,
		strings.Contains(err.Error(), "bounded source co-contributor readiness unavailable") ||
			strings.Contains(err.Error(), "wiki generation input snapshot changed"))
}

// A finalizing co-contributor with only a caption or a non-ready chunk must
// remain blocked; finalizing is never an unconditional status allowance.
func TestWikiBoundedSourceFinalizingIndexRejectsUnprovenCoContributorPostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_BOUNDED_SOURCE_POSTGRES") == "1" {
			t.Fatal("bounded source audit regression requires isolated PostgreSQL")
		}
		t.Skip("isolated PostgreSQL not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)
	kb, source, coSource := "bounded-audit-neg-kb", "bounded-audit-neg-source", "bounded-audit-neg-co"
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
	var anchor types.KnowledgeBase
	require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
	anchor.ID, anchor.Name = kb, kb
	require.NoError(t, db.Create(&anchor).Error)
	now := time.Now().UTC()
	addDoc := func(id string) {
		var doc types.Knowledge
		require.NoError(t, db.Where("id='public-two-doc'").Take(&doc).Error)
		doc.ID, doc.KnowledgeBaseID, doc.Channel = id, kb, "web"
		doc.ParseStatus, doc.EnableStatus = types.ParseStatusFinalizing, "enabled"
		doc.PendingSubtasksCount, doc.SummaryStatus = 1, types.SummaryStatusCompleted
		require.NoError(t, db.Create(&doc).Error)
		require.NoError(t, db.Create(&types.Chunk{
			ID: id + "-chunk", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content: "Verified current operational document explaining bounded audit rejection.", ChunkType: "text",
			IsEnabled: true, IndexStatus: "ready",
		}).Error)
		require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,?,?,?::jsonb,0,?)`,
			kb, id, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, now).Error)
	}
	addDoc(source)
	addDoc(coSource)
	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, source, coSource)
	index := &types.WikiPage{
		ID: "bounded-audit-neg-index", TenantID: 1, KnowledgeBaseID: kb, Slug: "index", Title: "Index",
		PageType: types.WikiPageTypeIndex, Status: types.WikiPageStatusPublished,
		Content: "Bounded audit synthetic index introduction.", Summary: "Synthetic summary.", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(genCtx, index))
	require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
	var blockRow struct {
		ID      int64
		Payload []byte
	}
	require.NoError(t, db.Raw(`SELECT id,payload FROM task_pending_ops
 WHERE scope='wiki_processing_state' AND scope_id=? AND task_type='wiki:state'`, kb).Scan(&blockRow).Error)
	var block repository.WikiProcessingBlock
	require.NoError(t, json.Unmarshal(blockRow.Payload, &block))
	block.RetryAfter = now.Add(-time.Minute)
	raw, _ := json.Marshal(block)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", blockRow.ID).Update("payload", raw).Error)

	// Non-ready chunk index status blocks the finalizing co-contributor.
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", coSource).
		Update("index_status", "processing").Error)
	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bounded source co-contributor readiness unavailable")
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", coSource).
		Update("index_status", "ready").Error)

	// A deleted co-contributor is never accepted by finalizing status.
	require.NoError(t, db.Exec("UPDATE knowledges SET deleted_at=? WHERE id=?", now, coSource).Error)
	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.True(t,
		strings.Contains(err.Error(), "bounded source co-contributor readiness unavailable") ||
			strings.Contains(err.Error(), "wiki generation input snapshot changed"))
}

// A finalizing co-contributor with a caption lacking its paired OCR is not
// image-complete and must fail even when every chunk row is index-ready.
func TestWikiBoundedSourceFinalizingIndexRejectsPartialImagePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_BOUNDED_SOURCE_POSTGRES") == "1" {
			t.Fatal("bounded source audit regression requires isolated PostgreSQL")
		}
		t.Skip("isolated PostgreSQL not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)
	kb, source, coSource := "bounded-audit-img-kb", "bounded-audit-img-source", "bounded-audit-img-co"
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
	var anchor types.KnowledgeBase
	require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
	anchor.ID, anchor.Name = kb, kb
	require.NoError(t, db.Create(&anchor).Error)
	now := time.Now().UTC()
	addDoc := func(id string, partial bool) {
		var doc types.Knowledge
		require.NoError(t, db.Where("id='public-two-doc'").Take(&doc).Error)
		doc.ID, doc.KnowledgeBaseID, doc.Channel = id, kb, "web"
		doc.ParseStatus, doc.EnableStatus = types.ParseStatusFinalizing, "enabled"
		doc.PendingSubtasksCount, doc.SummaryStatus = 1, types.SummaryStatusCompleted
		require.NoError(t, db.Create(&doc).Error)
		if partial {
			require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans
 (knowledge_id,attempt,span_id,parent_span_id,name,kind,status,input,output,metadata,started_at,finished_at,created_at,updated_at)
 VALUES (?,1,'s1','','multimodal.image[0]','generation','done','{}','{"outcome":"partial_failure","ocr_status":"failed"}','{}',?,?,?,?)`,
				id, now, now, now, now).Error)
		}
		require.NoError(t, db.Create(&types.Chunk{
			ID: id + "-text", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content: "Scanned document text before image processing.", ChunkType: "text", IsEnabled: true, IndexStatus: "ready",
		}).Error)
		require.NoError(t, db.Create(&types.Chunk{
			ID: id + "-caption", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content: "Caption for an image whose OCR evidence is incomplete.", ChunkType: "image_caption",
			ParentChunkID: id + "-text", IsEnabled: true, IndexStatus: "ready",
		}).Error)
		require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,?,?,?::jsonb,0,?)`,
			kb, id, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, now).Error)
	}
	addDoc(source, false)
	addDoc(coSource, true)
	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, source, coSource)
	index := &types.WikiPage{
		ID: "bounded-audit-img-index", TenantID: 1, KnowledgeBaseID: kb, Slug: "index", Title: "Index",
		PageType: types.WikiPageTypeIndex, Status: types.WikiPageStatusPublished,
		Content: "Bounded audit synthetic index introduction for image case.", Summary: "Synthetic summary.", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(genCtx, index))
	require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
	var blockRow struct {
		ID      int64
		Payload []byte
	}
	require.NoError(t, db.Raw(`SELECT id,payload FROM task_pending_ops
 WHERE scope='wiki_processing_state' AND scope_id=? AND task_type='wiki:state'`, kb).Scan(&blockRow).Error)
	var block repository.WikiProcessingBlock
	require.NoError(t, json.Unmarshal(blockRow.Payload, &block))
	block.RetryAfter = now.Add(-time.Minute)
	raw, _ := json.Marshal(block)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", blockRow.ID).Update("payload", raw).Error)

	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bounded source co-contributor readiness unavailable")
}
