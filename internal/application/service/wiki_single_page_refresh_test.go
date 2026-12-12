package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

func TestWikiSinglePageRefreshPostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		t.Skip("requires isolated PostgreSQL")
	}
	for _, scenario := range []string{
		"refresh", "source-changed", "page-changed", "revoked", "foreign-tenant",
		"existing-operation", "uncertain-call", "existing-proof", "zero-cap",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "0") // synthetic model; physical budget is tested separately below
			db, svc, old := wikiPublishedSourceRefreshFixture(t, false)
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
			require.NoError(t, db.Model(&types.WikiPage{}).Where("id=?", old.ID).
				Updates(map[string]any{"last_edit_source": "pipeline", "last_editor_id": ""}).Error)
			require.NoError(t, db.Where("page_id=?", old.ID).Delete(&repository.WikiMCPProvenance{}).Error)
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
			prepare := func(tenant uint64, callBudget int, expected string, apply bool,
			) (*repository.WikiSinglePageRefreshPreview, error) {
				return repository.PrepareWikiSinglePageRefresh(ctx, db, tenant, "public-two", "public-two-doc",
					old.ID, callBudget, expected, apply)
			}
			plan, err := prepare(1, 1, "", false)
			require.NoError(t, err)
			require.Nil(t, plan.Plan)
			var ops int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&ops).Error)
			require.Zero(t, ops, "preview cannot create source or repair work")
			var sourceBefore types.Knowledge
			require.NoError(t, db.First(&sourceBefore, "id=?", "public-two-doc").Error)
			switch scenario {
			case "source-changed":
				require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", "public-two-doc").
					Update("title", "a different source revision").Error)
			case "page-changed":
				require.NoError(t, db.Model(&types.WikiPage{}).Where("id=?", old.ID).
					Update("title", "another subject").Error)
			case "revoked":
				require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", "public-two-doc").
					Update("enable_status", "disabled").Error)
			case "foreign-tenant":
				_, err = prepare(2, 1, plan.Snapshot, true)
				require.Error(t, err)
				return
			case "existing-operation":
				require.NoError(t, db.Create(&types.TaskPendingOp{
					TenantID: 1, Scope: "knowledge_base", ScopeID: "public-two", TaskType: "wiki:ingest",
					Op: "ingest", DedupKey: "public-two-doc", Payload: json.RawMessage(`{}`),
				}).Error)
			case "uncertain-call":
				recorder := repository.NewPhysicalModelRecorder(db)
				m := physicalcall.Metadata{
					TenantID: 1, KnowledgeBaseID: "public-two", ModelID: "model",
					LogicalOperationID: "unresolved", DocumentIDs: []string{"public-two-doc"}, WikiPageSlug: old.Slug,
				}
				require.NoError(t, recorder.Start(ctx, physicalcall.Started{
					PhysicalCallID: strings.Repeat("a", 32),
					Metadata:       m, StartedAt: time.Now().UTC(),
				}))
			case "existing-proof":
				work, err := svc.personalWikiProofContext(ctx, "public-two", "public-two-doc")
				require.NoError(t, err)
				candidate := &types.WikiPage{
					ID: old.ID, TenantID: 1, KnowledgeBaseID: "public-two", Slug: old.Slug,
					Title: old.Title, PageType: "concept", Status: "published", Content: "new verified contribution",
					SourceRefs: types.StringArray{"public-two-doc"},
				}
				_, err = svc.wikiService.CreatePage(work, candidate)
				require.NoError(t, err)
			case "zero-cap":
				_, err = prepare(1, 0, plan.Snapshot, true)
				require.Error(t, err)
				return
			}
			admitted, err := prepare(1, 1, plan.Snapshot, true)
			if scenario != "refresh" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, admitted.Plan)
			_, err = prepare(1, 1, plan.Snapshot, true)
			require.Error(t, err, "duplicate apply cannot mint another operation or cap")
			work, err := svc.personalWikiProofContext(ctx, "public-two", "public-two-doc")
			require.NoError(t, err)
			repo := svc.wikiService.(*wikiPageService).repo
			work, err = repository.ActivateWikiSourceRecovery(work, repo, admitted.Plan.PlanID,
				"public-two-doc", admitted.Plan.OperationID)
			require.NoError(t, err)
			_, err = repo.GetBySlug(work, "public-two", old.Slug)
			require.ErrorIs(t, err, repository.ErrWikiPageNotFound, "historical body stays outside generation reads")
			op := WikiPendingOp{KnowledgeID: "public-two-doc", DerivedRefreshOnly: true}
			updates := reconcileWikiDerivedRefresh(work, op, nil)
			require.Len(t, updates, 1)
			require.Empty(t, collectTaxonomyItems(map[string][]SlugUpdate{old.Slug: updates}))
			model := &derivedRefreshModel{answer: `{"supported":true,"summary":"Current facts",` +
				`"markdown":"# Before\nOnly current verified facts."}`}
			changed, _, _, err := svc.reduceSlugUpdates(work, model, "public-two", old.Slug,
				updates, 1, &WikiBatchContext{}, nil)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, 1, model.calls)
			require.NotContains(t, model.messages[0].Content, old.Content)
			var current types.WikiPage
			require.NoError(t, db.First(&current, "id=?", old.ID).Error)
			require.Equal(t, old.Slug, current.Slug)
			require.Equal(t, old.Version+1, current.Version)
			var revision types.WikiPageRevision
			require.NoError(t, db.First(&revision, "page_id=? AND version=?", old.ID, old.Version).Error)
			require.Equal(t, old.Content, revision.Content)
			var sourceAfter types.Knowledge
			require.NoError(t, db.First(&sourceAfter, "id=?", sourceBefore.ID).Error)
			require.Equal(t, sourceBefore, sourceAfter, "refresh owns no document state, slot or attempt")
			var proof repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", old.ID).Take(&proof).Error)
			var sources map[string]string
			require.NoError(t, json.Unmarshal([]byte(proof.SourceVersions), &sources))
			require.Len(t, sources, 1)
			// Enforce the existing durable cap independently of the synthetic provider.
			m := physicalcall.Metadata{
				TenantID: 1, KnowledgeBaseID: "public-two", ModelID: "model",
				LogicalOperationID: "fresh-page", DocumentIDs: []string{"public-two-doc"}, WikiPageSlug: old.Slug,
				WikiPageID:     old.ID,
				RecoveryPlanID: admitted.Plan.PlanID, RecoveryKnowledgeID: "public-two-doc",
				RecoverySourceVersion: admitted.Plan.SourceVersion,
			}
			recorder := repository.NewPhysicalModelRecorder(db)
			paid := physicalcall.Started{
				PhysicalCallID: strings.Repeat("b", 32), Metadata: m, StartedAt: time.Now().UTC(),
			}
			require.NoError(t, recorder.Start(ctx, paid))
			paid.PhysicalCallID, paid.Metadata.LogicalOperationID = strings.Repeat("c", 32), "second-call"
			require.ErrorIs(t, recorder.Start(ctx, paid),
				physicalcall.ErrRecoveryBudgetExhausted)
		})
	}
}

func TestWikiSinglePageRefreshPostgresRecordedGeneration(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		t.Skip("requires isolated PostgreSQL")
	}
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	f := prepareWikiSelectionFixture(t)
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	var calls atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "UNPROVED_OLD_FACTS")
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(types.ChatResponse{
			Content: `{"supported":true,"summary":"Verified source only",` +
				`"markdown":"# Target\nA current verified source contribution."}`, FinishReason: "stop",
		})
	}))
	defer provider.Close()
	svc, model := checkpointTestComposition(f.DB, provider)
	repo := svc.wikiService.(*wikiPageService).repo
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	initial := checkpointSourceContext(t, repo)
	old := &types.WikiPage{
		ID: "single-page-recorded", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/recorded-refresh",
		Title: "Target", Content: "UNPROVED_OLD_FACTS", PageType: "concept", Status: "published", Version: 1,
		LastEditSource: types.WikiEditSourcePipeline, SourceRefs: types.StringArray{"public-two-doc"},
	}
	require.NoError(t, repo.Create(initial, old))
	require.NoError(t, f.DB.Where("page_id=?", old.ID).Delete(&repository.WikiMCPProvenance{}).Error)
	prepare := func(expected string, apply bool) (*repository.WikiSinglePageRefreshPreview, error) {
		return repository.PrepareWikiSinglePageRefresh(ctx, f.DB, 1, "public-two", "public-two-doc",
			old.ID, 1, expected, apply)
	}
	preview, err := prepare("", false)
	require.NoError(t, err)
	admitted, err := prepare(preview.Snapshot, true)
	require.NoError(t, err)
	work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	work = repository.WithWikiRecoveryBatch(work)
	work, err = repository.ActivateWikiSourceRecovery(work, repo, admitted.Plan.PlanID,
		"public-two-doc", admitted.Plan.OperationID)
	require.NoError(t, err)
	updates := reconcileWikiDerivedRefresh(work, WikiPendingOp{
		KnowledgeID: "public-two-doc", DerivedRefreshOnly: true, dbID: admitted.Plan.OperationID,
	}, nil)
	require.Len(t, updates, 1)
	changed, _, _, err := svc.reduceSlugUpdates(work, model, "public-two", old.Slug,
		updates, 1, &WikiBatchContext{}, nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 1, calls.Load())
	// A new worker resumes its own proved draft rather than spending another cap.
	work, _, err = repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	work = repository.WithWikiRecoveryBatch(work)
	work, err = repository.ActivateWikiSourceRecovery(work, repo, admitted.Plan.PlanID,
		"public-two-doc", admitted.Plan.OperationID)
	require.NoError(t, err)
	updates = reconcileWikiDerivedRefresh(work, WikiPendingOp{
		KnowledgeID: "public-two-doc", DerivedRefreshOnly: true, dbID: admitted.Plan.OperationID,
	}, nil)
	changed, _, _, err = svc.reduceSlugUpdates(work, model, "public-two", old.Slug,
		updates, 1, &WikiBatchContext{}, nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, svc.publishDraftPages(work, "public-two", []string{old.Slug}))
	store := repository.PersonalWikiStore{DB: f.DB}
	visible, _, err := store.VerifiedPages(ctx, 1, "public-two", []string{"public-two-doc"})
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, old.ID, visible[0].ID)
	work, _, err = repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two", "public-two-doc")
	require.NoError(t, err)
	work = repository.WithWikiRecoveryBatch(work)
	work, err = repository.ActivateWikiSourceRecovery(work, repo, admitted.Plan.PlanID,
		"public-two-doc", admitted.Plan.OperationID)
	require.NoError(t, err)
	updates = reconcileWikiDerivedRefresh(work, WikiPendingOp{
		KnowledgeID: "public-two-doc", DerivedRefreshOnly: true, dbID: admitted.Plan.OperationID,
	}, nil)
	changed, _, _, err = svc.reduceSlugUpdates(work, model, "public-two", old.Slug,
		updates, 1, &WikiBatchContext{}, nil)
	require.NoError(t, err)
	require.False(t, changed)
	require.EqualValues(t, 1, calls.Load(), "a completed page is not generated again")
	var persisted int64
	require.NoError(t, f.DB.Table("wiki_generation_checkpoints").Where("page_slug=? AND state='persisted'",
		old.Slug).Count(&persisted).Error)
	require.EqualValues(t, 1, persisted)
	// Publication is complete. Do not enqueue KB-wide synthesis outside the
	// reviewed page budget, including if the application is later rolled back.
	svc.knowledgeSvc.(*knowledgeService).config = &config.Config{
		PersonalMCP: &config.PersonalMCPConfig{Enabled: true},
	}
	svc.knowledgeRepo = repository.NewKnowledgeRepository(f.DB)
	svc.pendingRepo = repository.NewTaskPendingOpsRepository(f.DB)
	svc.kbService = &wikiGuardKBService{kb: &types.KnowledgeBase{
		ID: "public-two", TenantID: 1, SummaryModelID: "must-not-be-loaded",
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
	}}
	svc.task = &wikiGuardTaskQueue{}
	_, err = svc.enqueueFinalize(work, WikiIngestPayload{
		TenantID: 1, KnowledgeBaseID: "public-two", RecoveryPlanID: admitted.Plan.PlanID,
	}, []string{old.Slug}, nil, []wikiFinalizeChange{{Action: wikiFinalizeAdded}}, nil)
	require.NoError(t, err)
	var rows []types.TaskPendingOp
	require.NoError(t, f.DB.Where("task_type=?", wikiFinalizeTaskType).Find(&rows).Error)
	require.Empty(t, rows, "exact-page repair must not trigger global synthesis")
	require.EqualValues(t, 1, calls.Load())
}

func TestWikiSinglePageRefreshOlderWorkerRejectsDelivery(t *testing.T) {
	oldMux := asynq.NewServeMux()
	called := false
	oldMux.HandleFunc(types.TypeWikiIngest, func(context.Context, *asynq.Task) error {
		called = true
		return nil
	})
	err := oldMux.ProcessTask(context.Background(), asynq.NewTask(types.TypeWikiPageRefresh,
		[]byte(`{"page_refresh_only":true}`)))
	require.Error(t, err)
	require.False(t, called, "rollback must preserve the new plan instead of treating it as ordinary ingestion")
}

type pageRefreshUnavailablePending struct {
	wikiKBGuardPendingRepo
	drained bool
}

func (r *pageRefreshUnavailablePending) DrainUnclaimedAndRelease(
	context.Context, string, string, string, string, time.Time,
) ([]string, error) {
	r.drained = true
	return nil, nil
}

func TestWikiSinglePageRefreshUnavailableRetainsAllWork(t *testing.T) {
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	for _, scenario := range []string{"kb-deleted", "wiki-disabled", "no-model", "model-deleted", "model-error"} {
		t.Run(scenario, func(t *testing.T) {
			kb := &types.KnowledgeBase{ID: "kb", IndexingStrategy: types.IndexingStrategy{WikiEnabled: true}}
			base := &wikiGuardKBService{kb: kb}
			model := &wikiUnavailableModelService{}
			switch scenario {
			case "kb-deleted":
				base.kb, base.err = nil, repository.ErrKnowledgeBaseNotFound
			case "wiki-disabled":
				kb.IndexingStrategy.WikiEnabled = false
			case "model-deleted", "model-error":
				kb.SummaryModelID = "model"
				model.err = ErrModelNotFound
				if scenario == "model-error" {
					model.err = errors.New("model configuration unavailable")
				}
			}
			pending := &pageRefreshUnavailablePending{}
			svc := &wikiIngestService{
				kbService: base, modelService: model, pendingRepo: pending,
				knowledgeSvc: &knowledgeService{config: &config.Config{
					PersonalMCP: &config.PersonalMCPConfig{Enabled: true},
				}},
			}
			payload, err := json.Marshal(WikiIngestPayload{
				TenantID: 1, KnowledgeBaseID: "kb",
				KnowledgeID: "11111111-1111-4111-8111-111111111111", RecoveryPlanID: strings.Repeat("a", 64),
				PageRefreshOnly: true,
			})
			require.NoError(t, err)
			err = svc.Handle(context.Background(), asynq.NewTask(types.TypeWikiPageRefresh, payload))
			require.ErrorContains(t, err, "work retained")
			require.False(t, pending.drained, "a bounded recovery cannot drain other source operations")
			require.Empty(t, pending.deletedKBs, "recovery does not own KB deletion cleanup")
		})
	}
}
