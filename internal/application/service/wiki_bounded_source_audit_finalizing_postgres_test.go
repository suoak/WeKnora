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
	bf := &boundedAuditFixture{t: t, db: db, ctx: ctx, repo: repo, kb: kb, source: source, co: co, indexID: indexID, now: time.Now().UTC()}
	bf.addDoc(source, types.ParseStatusFinalizing)
	bf.addDoc(co, types.ParseStatusFinalizing)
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
 VALUES (1,'wiki:ingest','knowledge_base',?,?,?,?::jsonb,0,?)`,
		b.kb, id, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, b.now).Error)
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
	require.NoError(b.t, b.db.Model(&types.TaskPendingOp{}).Where("id=?", row.ID).Update("payload", json.RawMessage(raw)).Error)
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
			require.NoError(t, b.db.Model(&types.Knowledge{}).Where("id=?", b.co).Update("pending_subtasks_count", 2).Error)
		}},
		{"summary_not_completed", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Knowledge{}).Where("id=?", b.co).Update("summary_status", "failed").Error)
		}},
		{"disabled_doc", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Knowledge{}).Where("id=?", b.co).Update("enable_status", "disabled").Error)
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
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).Update("index_status", "processing").Error)
		}},
		{"disabled_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).Update("is_enabled", false).Error)
		}},
		{"empty_chunk", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).Update("content", "   ").Error)
		}},
		{"edited_revision", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Model(&types.Chunk{}).Where("knowledge_id=?", b.co).Update("content_revision", 1).Error)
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
			require.NoError(t, b.db.Exec(`INSERT INTO knowledge_processing_spans
 (knowledge_id,attempt,span_id,parent_span_id,name,kind,status,input,output,metadata,started_at,finished_at,created_at,updated_at)
 VALUES (?,1,'s1','','multimodal.image[0]','generation','done','{}','{"outcome":"partial_failure","ocr_status":"failed"}','{}',?,?,?,?)`,
				b.co, b.now, b.now, b.now, b.now).Error)
		}},
		{"caption_without_ocr", func(t *testing.T, b *boundedAuditFixture) {
			require.NoError(t, b.db.Create(&types.Chunk{
				ID: b.co + "-caption", TenantID: 1, KnowledgeBaseID: b.kb, KnowledgeID: b.co,
				Content: "Caption without paired OCR", ChunkType: "image_caption",
				ParentChunkID: b.co + "-chunk", IsEnabled: true, IndexStatus: "ready",
			}).Error)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := setupBoundedAuditFixture(t, "bounded-audit-neg")
			tc.mutate(t, b)
			audit, err := b.audit()
			if tc.name == "missing_epoch" || tc.name == "stale_version" {
				// These corrupt canonical proof inputs before the finalizing
				// readiness proof can run. The audit must not certify the index
				// page or bind the co-contributor's version/epoch; fail closed
				// either by error or by page GenerationValid=false.
				rejected := err != nil
				if audit != nil {
					for i := range audit.Pages {
						if audit.Pages[i].Slug == "index" {
							if audit.Pages[i].GenerationValid {
								t.Fatalf("corrupted co-contributor accepted as valid index proof")
							}
							rejected = true
						}
					}
					_, bound := audit.SourceVersions[b.co]
					require.False(t, bound, "corrupted co-contributor must not be bound into SourceVersions")
				}
				require.True(t, rejected, "bad epoch/version must fail closed")
				return
			}
			require.Error(t, err)
			require.True(t,
				strings.Contains(err.Error(), "bounded source co-contributor readiness unavailable") ||
					strings.Contains(err.Error(), "wiki generation input snapshot changed"),
				"unexpected rejection reason: %v", err)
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
		require.NoError(t, db.Create(&types.Chunk{
			ID: id + "-c", TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id,
			Content:   "Verified current operational source content for the 610-source index audit shape.",
			ChunkType: "text", IsEnabled: true, IndexStatus: "ready",
		}).Error)
		if id == "bounded-610-source" {
			require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (tenant_id, task_type, scope, scope_id, op, dedup_key, payload, fail_count, enqueued_at)
 VALUES (1,'wiki:ingest','knowledge_base',?,?,?,?::jsonb,0,?)`,
				kb, id, id, `{"op":"ingest","attempt":1,"language":"zh-CN","knowledge_id":"`+id+`"}`, now).Error)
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
