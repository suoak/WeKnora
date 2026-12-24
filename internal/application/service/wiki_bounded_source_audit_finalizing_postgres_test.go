package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type boundedAuditFixture struct {
	t       *testing.T
	db      *gorm.DB
	ctx     context.Context
	repo    interfaces.WikiPageRepository
	kb      string
	source  string
	co      string
	indexID string
	now     time.Time
}

// requireBoundedAuditPostgres uses the same isolated PostgreSQL/Redis setup as
// the existing source-recovery CLI regression. Missing infrastructure is a
// hard failure when CI requires it; it is never silently skipped in that job.
func requireBoundedAuditPostgres(t *testing.T) {
	t.Helper()
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_BOUNDED_SOURCE_POSTGRES") == "1" {
			t.Fatal("bounded source audit regression requires isolated PostgreSQL and Redis")
		}
		t.Skip("isolated PostgreSQL/Redis not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
}

// setupBoundedAuditFixture creates a tiny isolated KB with source + finalizing
// co-contributor and a real publication seal. It is synthetic test data only:
// no model, provider, credential or production connection is involved.
func setupBoundedAuditFixture(t *testing.T, kbPrefix string) *boundedAuditFixture {
	t.Helper()
	requireBoundedAuditPostgres(t)
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, err)
	require.Equal(t, "postgres", db.Name())
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)
	// Each test case receives a fresh isolated database; keep IDs short and
	// within the varchar(36) columns regardless of subtest name length.
	kb := kbPrefix
	source, co, indexID := kb+"-src", kb+"-co", kb+"-idx"
	if len(kb) > 36 || len(source) > 36 || len(co) > 36 || len(indexID) > 36 {
		t.Fatal("synthetic ID exceeds fixture varchar bounds")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
	var anchor types.KnowledgeBase
	require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
	anchor.ID, anchor.Name = kb, kb
	require.NoError(t, db.Create(&anchor).Error)
	bf := &boundedAuditFixture{
		t: t, db: db, ctx: ctx, repo: repo, kb: kb, source: source, co: co,
		indexID: indexID, now: time.Now().UTC(),
	}
	bf.addDoc(source, types.ParseStatusFinalizing)
	bf.addDoc(co, types.ParseStatusFinalizing)
	seedBoundedPipelineSpans(t, db, source, 1)
	seedBoundedPipelineSpans(t, db, co, 1)
	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, source, co)
	index := &types.WikiPage{
		ID: indexID, TenantID: 1, KnowledgeBaseID: kb, Slug: "index", Title: "Index",
		PageType: types.WikiPageTypeIndex, Status: types.WikiPageStatusPublished,
		Content: "Bounded audit synthetic index introduction with verified current pages.",
		Summary: "Bounded audit synthetic index summary.", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(genCtx, index))
	bf.makeBlocked()
	return bf
}

func (b *boundedAuditFixture) addDoc(id, parseStatus string) {
	b.t.Helper()
	var doc types.Knowledge
	require.NoError(b.t, b.db.Where("id='public-two-doc'").Take(&doc).Error)
	doc.ID, doc.KnowledgeBaseID, doc.Channel = id, b.kb, "web"
	doc.ParseStatus, doc.EnableStatus = parseStatus, "enabled"
	doc.PendingSubtasksCount, doc.SummaryStatus = 0, types.SummaryStatusCompleted
	if parseStatus == types.ParseStatusFinalizing {
		doc.PendingSubtasksCount = 1
	}
	require.NoError(b.t, b.db.Create(&doc).Error)
	require.NoError(b.t, b.db.Create(&types.Chunk{
		ID: id + "-chunk", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: id,
		Content:   "Verified current operational document explaining bounded audit provenance rules.",
		ChunkType: "text", IsEnabled: true, IndexStatus: "ready",
	}).Error)
	require.NoError(b.t, b.db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,'ingest',?,?::jsonb,0,?)`,
		b.kb, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, b.now).Error)
}

// seedBoundedPipelineSpans writes a complete settled processing span tree for
// one document attempt. It mirrors the producer's root/stage/image shape so
// the bounded audit's current-attempt fence can bind real parse evidence.
func seedBoundedPipelineSpans(t *testing.T, db *gorm.DB, id string, attempt int) {
	t.Helper()
	now := time.Now().UTC()
	rows := []struct{ spanID, parent, name, kind, status, output string }{
		{"root", "", "knowledge_processing", types.SpanKindRoot, types.SpanStatusDone, `{}`},
		{"docreader", "root", types.StageDocReader, types.SpanKindStage, types.SpanStatusDone, `{}`},
		{"chunking", "root", types.StageChunking, types.SpanKindStage, types.SpanStatusDone, `{}`},
		{"embedding", "root", types.StageEmbedding, types.SpanKindStage, types.SpanStatusDone, `{}`},
		{"multimodal", "root", types.StageMultimodal, types.SpanKindStage, types.SpanStatusDone, `{}`},
		{"postprocess", "root", types.StagePostProcess, types.SpanKindStage, types.SpanStatusDone, `{}`},
		{
			"image0", "multimodal", "multimodal.image[0]", types.SpanKindGeneration, types.SpanStatusDone,
			`{"outcome":"done","ocr_status":"ok"}`,
		},
	}
	for _, row := range rows {
		require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans
 (knowledge_id,attempt,span_id,parent_span_id,name,kind,status,input,output,metadata,
  started_at,finished_at,created_at,updated_at)
 VALUES (?,?,?,?,?,?,?,'{}',?::jsonb,'{}',?,?,?,?)`,
			id, attempt, row.spanID, row.parent, row.name, row.kind, row.status, row.output,
			now, now, now, now).Error)
	}
}

func (b *boundedAuditFixture) makeBlocked() {
	b.t.Helper()
	require.NoError(b.t, repository.WriteWikiProcessingBlock(b.ctx, b.repo, 1, b.kb, "verified_regeneration_required"))
	var row struct {
		ID      int64
		Payload []byte
	}
	require.NoError(b.t, b.db.Raw(`SELECT id,payload FROM task_pending_ops
 WHERE scope='wiki_processing_state' AND scope_id=? AND task_type='wiki:state'`, b.kb).Scan(&row).Error)
	var block repository.WikiProcessingBlock
	require.NoError(b.t, json.Unmarshal(row.Payload, &block))
	block.RetryAfter = time.Now().UTC().Add(-time.Minute)
	raw, err := json.Marshal(block)
	require.NoError(b.t, err)
	require.NoError(
		b.t,
		b.db.Model(&types.TaskPendingOp{}).Where("id=?", row.ID).Update("payload", json.RawMessage(raw)).Error,
	)
}

func (b *boundedAuditFixture) audit() (*repository.WikiBoundedSourceAudit, error) {
	return repository.AuditWikiBoundedSourceRecovery(b.ctx, b.db, 1, b.kb, b.source)
}

// TestWikiBoundedSourceFinalizingIndexCoContributorPostgres is the positive
// bounded-audit case: a shared index page includes 610-style multiple sources,
// including finalizing co-contributors with complete current evidence. The
// audit must name both sources and their current versions, never mutate state.
func TestWikiBoundedSourceFinalizingIndexCoContributorPostgres(t *testing.T) {
	b := setupBoundedAuditFixture(t, "bounded-audit-pos")
	audit, err := b.audit()
	require.NoError(b.t, err, "finalizing index co-contributor with complete current evidence must be audited")
	require.Equal(b.t, "source-v1", audit.Scope)
	require.Equal(b.t, b.source, audit.SourceID)
	require.Contains(b.t, audit.SourceVersions, b.source)
	require.Contains(b.t, audit.SourceVersions, b.co)
	require.Contains(b.t, audit.SourceEpochs, b.co)
	require.NotEmpty(b.t, audit.SourceEpochs[b.co])
	var indexRow *repository.WikiRecoveryPageAudit
	for i := range audit.Pages {
		if audit.Pages[i].Slug == "index" {
			indexRow = &audit.Pages[i]
		}
	}
	require.NotNil(b.t, indexRow)
	require.True(b.t, indexRow.GenerationValid)
	require.Equal(b.t, 2, indexRow.ProofSourceSize)
	require.Equal(b.t, 1, audit.SourceAttempts[b.source])
	require.Equal(b.t, 1, audit.SourceAttempts[b.co])
	require.NotEmpty(b.t, audit.SourceSpanFence[b.source])
	require.NotEmpty(b.t, audit.SourceSpanFence[b.co])
}

// TestWikiBoundedSourceFinalizingIndexAttemptFencePostgres proves a
// superseded attempt's failure never blocks a current successful attempt, and
// a span-only change to the bound attempt invalidates later admission.
func TestWikiBoundedSourceFinalizingIndexAttemptFencePostgres(t *testing.T) {
	b := setupBoundedAuditFixture(t, "bounded-attempt-pos")
	audit, err := b.audit()
	require.NoError(b.t, err)
	fence, ok := audit.SourceSpanFence[b.co]
	require.True(b.t, ok)
	require.NotEmpty(b.t, fence)
	// Prior attempt 1 failed permanently; attempt 2 is the current source proof.
	require.NoError(b.t, b.db.Model(&types.KnowledgeProcessingSpan{}).
		Where("knowledge_id=? AND attempt=1", b.co).
		Updates(map[string]any{"status": types.SpanStatusFailed, "output": `{"outcome":"partial_failure"}`}).Error)
	seedBoundedPipelineSpans(t, b.db, b.co, 2)
	require.NoError(b.t, b.db.Exec(`UPDATE task_pending_ops SET payload=CAST(? AS jsonb)
 WHERE scope='knowledge_base' AND scope_id=? AND dedup_key=?`,
		`{"op":"ingest","attempt":2,"language":"zh-CN","knowledge_id":"`+b.co+`"}`, b.kb, b.co).Error)
	// Attempt 1 failure stays historical; audit binds current attempt 2.
	first, err := b.audit()
	require.NoError(b.t, err)
	second, err := b.audit()
	require.NoError(b.t, err)
	require.Equal(b.t, 2, first.SourceAttempts[b.co])
	require.Equal(b.t, first.SourceSpanFence[b.co], second.SourceSpanFence[b.co])
	require.NotEqual(b.t, fence, first.SourceSpanFence[b.co], "bound attempt changed the fence")
	// A span-only update on the bound attempt changes the fence without any
	// knowledge/chunk epoch or version change.
	require.NoError(b.t, b.db.Model(&types.KnowledgeProcessingSpan{}).
		Where("knowledge_id=? AND attempt=2 AND span_id='postprocess'", b.co).
		Update("updated_at", time.Now().UTC().Add(time.Second)).Error)
	thirds, err := b.audit()
	require.NoError(b.t, err, "span-only change is visible through the audit fence")
	require.NotEqual(b.t, first.SourceSpanFence[b.co], thirds.SourceSpanFence[b.co])
	// Re-running audit records the new fence; admission must then compare it
	// against the persisted reviewed fence and reject the drift.
	require.NotEqual(b.t, first.Snapshot, thirds.Snapshot)
	// A failed/partial multimodal result in the bound attempt fails closed.
	require.NoError(b.t, b.db.Model(&types.KnowledgeProcessingSpan{}).
		Where("knowledge_id=? AND attempt=2 AND span_id='image0'", b.co).
		Updates(map[string]any{"status": types.SpanStatusFailed, "output": `{"outcome":"failed"}`}).Error)
	_, err = b.audit()
	require.Error(b.t, err)
	require.Contains(b.t, err.Error(), "bounded source co-contributor readiness unavailable")
}

// TestWikiBoundedSourceFinalizingIndexRejectsUnprovenCoContributorPostgres
// covers finalizing co-contributors that lack complete ready evidence, are
// disabled, deleted, held, pending!=1, summary incomplete, or have bad epoch.
// Finalizing is never an unconditional status allowance.
func TestWikiBoundedSourceFinalizingIndexRejectsUnprovenCoContributorPostgres(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, b *boundedAuditFixture)
	}{
		{"pending_not_one", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Knowledge{}).
				Where("id=?", b.co).Update("pending_subtasks_count", 2).Error)
		}},
		{"summary_not_completed", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Knowledge{}).
				Where("id=?", b.co).Update("summary_status", "failed").Error)
		}},
		{"disabled_doc", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Knowledge{}).
				Where("id=?", b.co).Update("enable_status", "disabled").Error)
		}},
		{"deleted_doc", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Exec("UPDATE knowledges SET deleted_at=? WHERE id=?", b.now, b.co).Error)
		}},
		{"held_doc", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at) VALUES(1,?,?,?,1,?)`,
				b.indexID, "trash-"+b.co, b.co, b.now).Error)
		}},
		{"nonready_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(
				t,
				b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).
					Update("index_status", "processing").Error,
			)
		}},
		{"disabled_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).
				Where("knowledge_id=?", b.co).Update("is_enabled", false).Error)
		}},
		{"empty_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).Update("content", "   ").Error)
		}},
		{"edited_revision", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).
				Where("knowledge_id=?", b.co).Update("content_revision", 1).Error)
		}},
		{"deleted_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Exec("UPDATE chunks SET deleted_at=? WHERE knowledge_id=?", b.now, b.co).Error)
		}},
		{"missing_epoch", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Exec("DELETE FROM document_access_epochs WHERE knowledge_id=?", b.co).Error)
		}},
		{"stale_version", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).
				Update("content", "Changed after publication seal").Error)
		}},
		{"partial_multimodal", func(t *testing.T, b *boundedAuditFixture) {
			partial := `{"outcome":"partial_failure","ocr_status":"failed"}`
			require.NoError(t, b.db.Model(&types.KnowledgeProcessingSpan{}).
				Where("knowledge_id=? AND name='multimodal.image[0]'", b.co).
				Update("output", gorm.Expr(`CAST(? AS jsonb)`, partial)).Error)
		}},
		{"current_attempt_failed", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.KnowledgeProcessingSpan{}).
				Where("knowledge_id=? AND span_id='image0'", b.co).
				Updates(map[string]any{"status": types.SpanStatusFailed, "output": `{"outcome":"failed"}`}).Error)
		}},
		{"stale_bound_attempt", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Exec(`INSERT INTO knowledge_processing_spans
 (knowledge_id,attempt,span_id,parent_span_id,name,kind,status,input,output,metadata,
  started_at,finished_at,created_at,updated_at)
 VALUES (?,2,'root2','','knowledge_processing','root','running','{}','{}','{}',?,NULL,?,?)`,
				b.co, b.now, b.now, b.now).Error)
		}},
		{"bad_image_identity", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-caption", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "Caption without verifiable image identity", ChunkType: "image_caption",
				ParentChunkID: b.co + "-chunk", IsEnabled: true, IndexStatus: "ready",
				ImageInfo: `[{"url":"image-a"}]`,
			}).Error)
		}},
		{"caption_without_ocr", func(t *testing.T, b *boundedAuditFixture) {
			imageInfo := `[{"sha256":"` + strings.Repeat("a", 64) +
				`","url":"image-a","original_url":"image-a"}]`
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-caption", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "Caption without paired OCR", ChunkType: "image_caption",
				ParentChunkID: b.co + "-chunk", IsEnabled: true, IndexStatus: "ready",
				ImageInfo: imageInfo,
			}).Error)
		}},
		{"different_image_same_parent", func(t *testing.T, b *boundedAuditFixture) {
			captionInfo := `[{"sha256":"` + strings.Repeat("b", 64) +
				`","url":"image-b","original_url":"image-b"}]`
			ocrInfo := `[{"sha256":"` + strings.Repeat("a", 64) +
				`","url":"image-a","original_url":"image-a"}]`
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-caption", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "Caption image B", ChunkType: "image_caption",
				ParentChunkID: b.co + "-chunk", IsEnabled: true, IndexStatus: "ready", ImageInfo: captionInfo,
			}).Error)
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-ocr", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "OCR image A", ChunkType: "image_ocr",
				ParentChunkID: b.co + "-chunk", IsEnabled: true, IndexStatus: "ready", ImageInfo: ocrInfo,
			}).Error)
		}},
		{"empty_parent_image_pair", func(t *testing.T, b *boundedAuditFixture) {
			imageInfo := `[{"sha256":"` + strings.Repeat("a", 64) +
				`","url":"image-a","original_url":"image-a"}]`
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-caption", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "Caption image A", ChunkType: "image_caption",
				ParentChunkID: "", IsEnabled: true, IndexStatus: "ready", ImageInfo: imageInfo,
			}).Error)
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-ocr", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "OCR image A", ChunkType: "image_ocr",
				ParentChunkID: "", IsEnabled: true, IndexStatus: "ready", ImageInfo: imageInfo,
			}).Error)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := setupBoundedAuditFixture(t, "bounded-audit-neg")
			tc.mutate(t, b)
			audit, err := b.audit()
			if err != nil {
				return // the mutation made the canonical page proof fail closed
			}
			require.NotNil(t, audit)
			indexChecked := false
			for i := range audit.Pages {
				if audit.Pages[i].Slug != "index" {
					continue
				}
				indexChecked = true
				require.False(t, audit.Pages[i].GenerationValid,
					"mutation %s must not leave index proof valid", tc.name)
				require.Equal(t, "verification_required", audit.Pages[i].Reason)
			}
			require.True(t, indexChecked, "index page must be represented after fail-closed audit")
			require.NotContains(t, audit.SourceVersions, b.co,
				"rejected co-contributor %s must not be bound into SourceVersions", tc.name)
			require.NotContains(t, audit.SourceEpochs, b.co,
				"rejected co-contributor %s must not be bound into SourceEpochs", tc.name)
			require.Contains(t, audit.SourceVersions, b.source,
				"original target source binding remains present")
		})
	}
}

// TestWikiBoundedSourceNonIndexKeepsCompletedOnlyRulePostgres proves the
// finalizing allowance is scoped to the shared index page: a non-index page
// whose seal includes a finalizing co-contributor keeps the pre-existing
// completed-only rule, so that page's generation proof is invalid and its
// co-contributor is never bound into candidate versions/epochs.
func TestWikiBoundedSourceNonIndexKeepsCompletedOnlyRulePostgres(t *testing.T) {
	b := setupBoundedAuditFixture(t, "bounded-audit-nonidx-")
	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(b.ctx, b.repo, b.kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, b.source, b.co)
	shared := &types.WikiPage{
		ID: b.indexID + "-concept", TenantID: 1, KnowledgeBaseID: b.kb,
		Slug: "concept/audit-non-index", Title: "Audit non-index", PageType: types.WikiPageTypeConcept,
		Status: types.WikiPageStatusPublished, Content: "Verified concept page with source and co-contributor.",
		Summary: "Verified concept summary.", Version: 1,
		SourceRefs: types.StringArray{b.source, b.co}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, b.repo.Create(genCtx, shared))
	// The new concept page has its own seal source set containing the finalizing
	// co-contributor; unlike the index page it must be marked invalid and must
	// not bind that co-contributor into the bounded source version/epoch maps.
	audit, err := b.audit()
	if err != nil {
		require.Contains(t, err.Error(), "wiki generation input snapshot changed")
		return
	}
	found := false
	for i := range audit.Pages {
		if audit.Pages[i].Slug == "concept/audit-non-index" {
			found = true
			require.False(t, audit.Pages[i].GenerationValid)
			require.Equal(t, "verification_required", audit.Pages[i].Reason)
		}
	}
	require.True(t, found, "non-index related page must be audited")
	_, bound := audit.SourceVersions[b.co]
	require.False(t, bound, "finalizing co-contributor on non-index page must not be bound")
	_, bound = audit.SourceVersions[b.source]
	require.True(t, bound)
}

// TestWikiBoundedSourceFinalizingIndex610ShapePostgres reproduces the 610-source
// index shape from production read-only evidence: 484 completed + 126
// finalizing contributors in one index seal. The audit must accept the complete
// ready set and return all 610 current source versions; removing/changing a
// finalizing co-contributor must fail closed.
func TestWikiBoundedSourceFinalizingIndex610ShapePostgres(t *testing.T) {
	requireBoundedAuditPostgres(t)
	f := prepareWikiSelectionFixture(t)
	db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, err)
	require.Equal(t, "postgres", db.Name())
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewWikiPageRepository(db)
	kb := "bounded-audit-610"
	// Reset the synthetic selection override so the per-test selection helper
	// does not count 610 additional documents against a separate KB.
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
	var anchor types.KnowledgeBase
	require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
	anchor.ID, anchor.Name = kb, kb
	require.NoError(t, db.Create(&anchor).Error)
	now := time.Now().UTC()
	ids := make([]string, 0, 610)
	finalizingIDs := make([]string, 0, 126)
	add := func(id string, finalizing bool) {
		var doc types.Knowledge
		require.NoError(t, db.Where("id='public-two-doc'").Take(&doc).Error)
		doc.ID, doc.KnowledgeBaseID, doc.Channel = id, kb, "web"
		doc.ParseStatus, doc.EnableStatus = types.ParseStatusCompleted, "enabled"
		doc.PendingSubtasksCount, doc.SummaryStatus = 0, types.SummaryStatusCompleted
		if finalizing {
			doc.ParseStatus, doc.PendingSubtasksCount = types.ParseStatusFinalizing, 1
		}
		require.NoError(t, db.Create(&doc).Error)
		if finalizing {
			seedBoundedPipelineSpans(t, db, id, 1)
		}
		require.NoError(t, db.Create(&types.Chunk{
			ID: id + "-c", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content:   "Verified current operational source content for the 610-source index audit shape.",
			ChunkType: "text", IsEnabled: true, IndexStatus: "ready",
		}).Error)
		if finalizing {
			require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,'ingest',?,?::jsonb,0,?)`,
				kb, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, now).Error)
		}
		ids = append(ids, id)
		if finalizing {
			finalizingIDs = append(finalizingIDs, id)
		}
	}
	source := "bounded-610-source"
	add(source, true)
	for i := 0; i < 125; i++ {
		add(fmt.Sprintf("bounded-610-f%03d", i), true)
	}
	for i := 0; i < 484; i++ {
		add(fmt.Sprintf("bounded-610-c%03d", i), false)
	}
	require.Len(t, ids, 610)
	require.Len(t, finalizingIDs, 126)
	genCtx, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb)
	require.NoError(t, err)
	genCtx, _ = repository.StartWikiInputTrace(genCtx, ids...)
	indexID := "bounded-610-index"
	index := &types.WikiPage{
		ID: indexID, TenantID: 1, KnowledgeBaseID: kb, Slug: "index", Title: "Index",
		PageType: types.WikiPageTypeIndex, Status: types.WikiPageStatusPublished,
		Content: "Bounded audit synthetic 610-source index introduction.", Summary: "Synthetic index summary.",
		Version: 1, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(genCtx, index))
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", indexID).Take(&seal).Error)
	var sealed map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &sealed))
	require.Len(t, sealed, 610)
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
	raw, err := json.Marshal(block)
	require.NoError(t, err)
	require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", blockRow.ID).Update("payload", raw).Error)

	audit, err := repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.NoError(t, err)
	require.Len(t, audit.SourceVersions, 610)
	require.Len(t, audit.SourceEpochs, 610)
	for _, id := range ids {
		require.Equal(t, sealed[id], audit.SourceVersions[id], "source version mismatch for %s", id)
		require.NotEmpty(t, audit.SourceEpochs[id])
	}
	var indexRow *repository.WikiRecoveryPageAudit
	for i := range audit.Pages {
		if audit.Pages[i].Slug == "index" {
			indexRow = &audit.Pages[i]
		}
	}
	require.NotNil(t, indexRow)
	require.True(t, indexRow.GenerationValid)
	require.Equal(t, 610, indexRow.ProofSourceSize)

	// A finalizing co-contributor with temporarily non-ready index status must
	// fail the entire bounded audit, preserving the complete-index gate.
	require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", finalizingIDs[1]).
		Update("index_status", "processing").Error)
	_, err = repository.AuditWikiBoundedSourceRecovery(ctx, db, 1, kb, source)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bounded source co-contributor readiness unavailable")
}
