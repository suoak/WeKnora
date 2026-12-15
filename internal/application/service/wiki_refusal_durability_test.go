package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/chat"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type recordedSpanEvent struct {
	SpanName     string
	Action       string
	ErrorCode    string
	ErrorMessage string
	ErrorDetail  error
}

type recordingSpanTracker struct {
	SpanTracker
	mu      sync.Mutex
	nextID  int
	events  []recordedSpanEvent
	created []*Span
}

func newRecordingSpanTracker() *recordingSpanTracker {
	return &recordingSpanTracker{SpanTracker: noopSpanTracker{}}
}

func (r *recordingSpanTracker) LatestAttempt(_ context.Context, _ string) int { return 1 }

func (r *recordingSpanTracker) LookupStage(_ context.Context, knowledgeID string, attempt int, stage string) *Span {
	return &Span{KnowledgeID: knowledgeID, Attempt: attempt, SpanID: "stage-" + stage, Name: stage, Kind: types.SpanKindStage}
}

func (r *recordingSpanTracker) BeginSubSpan(_ context.Context, parent *Span, name, kind string, _ types.JSONMap) *Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	sp := &Span{
		KnowledgeID:  parent.KnowledgeID,
		Attempt:      parent.Attempt,
		SpanID:       name + "-" + string(rune('a'+r.nextID)),
		ParentSpanID: parent.SpanID,
		Name:         name,
		Kind:         kind,
		Status:       types.SpanStatusRunning,
		StartedAt:    time.Now(),
	}
	r.created = append(r.created, sp)
	return sp
}

func (r *recordingSpanTracker) EndSpan(_ context.Context, span *Span, _ types.JSONMap) {
	if span == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedSpanEvent{SpanName: span.Name, Action: "end"})
}

func (r *recordingSpanTracker) FailSpan(_ context.Context, span *Span, errorCode, errorMessage string, errorDetail error) {
	if span == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedSpanEvent{
		SpanName: span.Name, Action: "fail", ErrorCode: errorCode, ErrorMessage: errorMessage, ErrorDetail: errorDetail,
	})
}

func (r *recordingSpanTracker) CancelSpan(_ context.Context, span *Span, errorCode, errorMessage string, errorDetail error) {
	if span == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedSpanEvent{
		SpanName: span.Name, Action: "cancel", ErrorCode: errorCode, ErrorMessage: errorMessage, ErrorDetail: errorDetail,
	})
}

func (r *recordingSpanTracker) snapshot() []recordedSpanEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedSpanEvent(nil), r.events...)
}

type scriptChatModel struct {
	calls int
	fn    func(ctx context.Context, messages []chat.Message, call int) (*types.ChatResponse, error)
}

func (*scriptChatModel) GetModelID() string   { return "script-model" }
func (*scriptChatModel) GetModelName() string { return "script-model" }
func (*scriptChatModel) ChatStream(context.Context, []chat.Message, *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	return nil, errors.New("unused")
}

func (m *scriptChatModel) Chat(ctx context.Context, messages []chat.Message, _ *chat.ChatOptions) (*types.ChatResponse, error) {
	m.calls++
	return m.fn(ctx, messages, m.calls)
}

type faultDeadLetterRepo struct {
	interfaces.TaskDeadLetterRepository
	failInsert bool
}

func (r *faultDeadLetterRepo) Insert(ctx context.Context, dl *types.TaskDeadLetter) error {
	if r.failInsert {
		return errors.New("dead letter insert failed")
	}
	return r.TaskDeadLetterRepository.Insert(ctx, dl)
}

func TestWikiIngestSpanClassification_InputSnapshotChangedVsRealError(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	wikiRepo := repository.NewWikiPageRepository(f.DB)
	pages := NewWikiPageService(wikiRepo, nil, nil, nil, nil, nil)
	chunkRepo := repository.NewChunkRepository(f.DB)
	knowledgeSvc := mvpLiveKnowledge{repo: repository.NewKnowledgeRepository(f.DB)}

	t.Run("map extract snapshot change cancels without legacy fallback", func(t *testing.T) {
		tracker := newRecordingSpanTracker()
		model := &scriptChatModel{fn: func(_ context.Context, _ []chat.Message, _ int) (*types.ChatResponse, error) {
			return nil, repository.ErrWikiMCPInputsChanged
		}}
		svc := &wikiIngestService{
			wikiService:  pages,
			knowledgeSvc: knowledgeSvc,
			chunkRepo:    chunkRepo,
			spanTracker:  tracker,
		}
		_, _, err := svc.mapOneDocument(
			context.Background(), model,
			WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"},
			WikiPendingOp{Op: WikiOpIngest, KnowledgeID: "public-two-doc", Language: "en"},
			svc.newWikiBatchContext("public-two", nil),
		)
		require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
		require.Equal(t, 1, model.calls, "snapshot change must abort immediately without legacy extractor fallback")
		events := tracker.snapshot()
		require.NotEmpty(t, events)
		for _, ev := range events {
			require.Equal(t, "cancel", ev.Action)
			require.Equal(t, "INPUT_SNAPSHOT_CHANGED", ev.ErrorCode)
		}
	})

	t.Run("map extract real error preserves EXTRACT_FAILED", func(t *testing.T) {
		tracker := newRecordingSpanTracker()
		model := &scriptChatModel{fn: func(_ context.Context, _ []chat.Message, _ int) (*types.ChatResponse, error) {
			return nil, errors.New("API request failed with status 400: bad schema")
		}}
		svc := &wikiIngestService{
			wikiService:  pages,
			knowledgeSvc: knowledgeSvc,
			chunkRepo:    chunkRepo,
			spanTracker:  tracker,
		}
		_, _, err := svc.mapOneDocument(
			context.Background(), model,
			WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"},
			WikiPendingOp{Op: WikiOpIngest, KnowledgeID: "public-two-doc", Language: "en"},
			svc.newWikiBatchContext("public-two", nil),
		)
		require.Error(t, err)
		require.Equal(t, 2, model.calls, "real pass0 error keeps legacy fallback")
		events := tracker.snapshot()
		require.NotEmpty(t, events)
		for _, ev := range events {
			require.Equal(t, "fail", ev.Action)
			require.Equal(t, "EXTRACT_FAILED", ev.ErrorCode)
		}
	})

	t.Run("map summary snapshot change cancels summary and wiki spans", func(t *testing.T) {
		tracker := newRecordingSpanTracker()
		model := &scriptChatModel{fn: func(_ context.Context, msgs []chat.Message, _ int) (*types.ChatResponse, error) {
			body := msgs[0].Content
			if strings.Contains(body, "Candidate") || strings.Contains(body, "candidate") || strings.Contains(body, "entities") {
				return &types.ChatResponse{Content: `{"entities":[],"concepts":[]}`, FinishReason: "stop"}, nil
			}
			return nil, repository.ErrWikiMCPInputsChanged
		}}
		svc := &wikiIngestService{
			wikiService:  pages,
			knowledgeSvc: knowledgeSvc,
			chunkRepo:    chunkRepo,
			spanTracker:  tracker,
		}
		_, _, err := svc.mapOneDocument(
			context.Background(), model,
			WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"},
			WikiPendingOp{Op: WikiOpIngest, KnowledgeID: "public-two-doc", Language: "en"},
			svc.newWikiBatchContext("public-two", nil),
		)
		require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
		var cancelCodes []string
		for _, ev := range tracker.snapshot() {
			if ev.Action == "cancel" {
				cancelCodes = append(cancelCodes, ev.SpanName+":"+ev.ErrorCode)
			}
		}
		require.Contains(t, cancelCodes, "postprocess.wiki.summary:INPUT_SNAPSHOT_CHANGED")
		require.Contains(t, cancelCodes, "postprocess.wiki:INPUT_SNAPSHOT_CHANGED")
	})

	t.Run("reduce snapshot change cancels pageSpan", func(t *testing.T) {
		tracker := newRecordingSpanTracker()
		wikiSpan := &Span{KnowledgeID: "public-two-doc", Attempt: 1, SpanID: "wiki-1", Name: "postprocess.wiki"}
		model := &scriptChatModel{fn: func(_ context.Context, _ []chat.Message, _ int) (*types.ChatResponse, error) {
			return nil, repository.ErrWikiMCPInputsChanged
		}}
		svc := &wikiIngestService{
			wikiService:  pages,
			knowledgeSvc: knowledgeSvc,
			spanTracker:  tracker,
		}
		_, _, _, err := svc.reduceSlugUpdates(
			context.Background(), model, "public-two", "concept/snapshot-cancel",
			[]SlugUpdate{{
				Slug: "concept/snapshot-cancel", Type: types.WikiPageTypeConcept,
				KnowledgeID: "public-two-doc", SourceRef: "public-two-doc", DocTitle: "canary",
				Item: extractedItem{Name: "canary", Details: "fact"},
			}},
			1,
			&WikiBatchContext{SlugTitleMany: func(context.Context, []string) map[string]string { return nil }},
			map[string]*Span{"public-two-doc": wikiSpan},
		)
		require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
		events := tracker.snapshot()
		require.Len(t, events, 1)
		require.Equal(t, "cancel", events[0].Action)
		require.Equal(t, "INPUT_SNAPSHOT_CHANGED", events[0].ErrorCode)
	})
}

func TestWikiIngestConflictRetry_DoesNotBurnFailBudgetAndArchivesOnExhaustion(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
	require.NoError(t, f.DB.Exec("UPDATE knowledges SET parse_status='finalizing', pending_subtasks_count=1 WHERE id='public-two-doc'").Error)

	pendingRepo := repository.NewTaskPendingOpsRepository(f.DB)
	dlRepo := &faultDeadLetterRepo{TaskDeadLetterRepository: repository.NewTaskDeadLetterRepository(f.DB)}
	wikiRepo := repository.NewWikiPageRepository(f.DB)
	pages := NewWikiPageService(wikiRepo, nil, nil, nil, nil, nil)
	queue := &dispatchQueue{}
	tracker := newRecordingSpanTracker()

	opBytes, err := json.Marshal(WikiPendingOp{
		Op: WikiOpIngest, KnowledgeID: "public-two-doc", Language: "en", Attempt: 1,
	})
	require.NoError(t, err)
	pendingRow := &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "public-two-doc", Payload: opBytes, EnqueuedAt: time.Now().UTC(),
	}
	require.NoError(t, pendingRepo.Enqueue(context.Background(), pendingRow))

	svc := &wikiIngestService{
		wikiService:    pages,
		knowledgeSvc:   mvpLiveKnowledge{repo: repository.NewKnowledgeRepository(f.DB)},
		knowledgeRepo:  repository.NewKnowledgeRepository(f.DB),
		pendingRepo:    pendingRepo,
		deadLetterRepo: dlRepo,
		task:           queue,
		spanTracker:    tracker,
	}
	payload := WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"}
	op := WikiPendingOp{Op: WikiOpIngest, KnowledgeID: "public-two-doc", Attempt: 1, dbID: pendingRow.ID}

	for attempt := 1; attempt <= repository.WikiMaxConflictRetries; attempt++ {
		claimed, claimErr := pendingRepo.ClaimBatch(context.Background(), wikiTaskType, wikiTaskScope, "public-two", 1,
			time.Now().Add(-time.Hour))
		require.NoError(t, claimErr)
		require.Len(t, claimed, 1)
		ownedCtx := types.WithWikiClaimOwner(context.Background(), 1, "public-two",
			map[int64]time.Time{pendingRow.ID: *claimed[0].ClaimedAt})

		backoff, reqErr := svc.requeueConflictOps(ownedCtx, payload, []WikiPendingOp{op},
			map[string]string{"public-two-doc": "input_snapshot_changed"}, nil)
		require.NoError(t, reqErr)
		require.Equal(t, repository.WikiConflictBackoff(attempt), backoff)

		// Early re-delivery check must deny model execution without incrementing conflict count.
		eligible, nextAt, _, eligErr := repository.CheckWikiConflictRetryEligibility(
			context.Background(), wikiRepo, 1, "public-two", pendingRow.ID, time.Now().UTC(),
		)
		require.NoError(t, eligErr)
		require.False(t, eligible)
		require.True(t, nextAt.After(time.Now().UTC()))

		// fail_count on the ingest row must remain 0.
		var stored types.TaskPendingOp
		require.NoError(t, f.DB.Where("id=?", pendingRow.ID).Take(&stored).Error)
		require.Equal(t, 0, stored.FailCount)
		time.Sleep(10 * time.Millisecond)
	}

	// On the 6th conflict, if dead-letter insert fails, pending row, conflict count, and finalizing slot MUST be retained.
	dlRepo.failInsert = true
	claimed, err := pendingRepo.ClaimBatch(context.Background(), wikiTaskType, wikiTaskScope, "public-two", 1,
		time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	ownedCtx := types.WithWikiClaimOwner(context.Background(), 1, "public-two",
		map[int64]time.Time{pendingRow.ID: *claimed[0].ClaimedAt})
	_, reqErr := svc.requeueConflictOps(ownedCtx, payload, []WikiPendingOp{op},
		map[string]string{"public-two-doc": "input_snapshot_changed"}, nil)
	require.Error(t, reqErr)

	var remaining int64
	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", pendingRow.ID).Count(&remaining).Error)
	require.EqualValues(t, 1, remaining, "failed dead-letter archive must retain pending row")
	var subCount int
	require.NoError(t, f.DB.Table("knowledges").Select("pending_subtasks_count").Where("id=?", "public-two-doc").Scan(&subCount).Error)
	require.Equal(t, 1, subCount, "failed dead-letter archive must not release finalizing slot")

	// Backfill NextEligibleAt into the past and re-deliver through processWikiIngest while
	// dead-letter insert is STILL failing: must NOT call model, must keep ConflictCount=6,
	// pending row, and finalizing slot intact.
	require.NoError(t, f.DB.Model(&types.KnowledgeBase{}).Where("id='public-two'").
		Update("indexing_strategy", types.IndexingStrategy{WikiEnabled: true}).Error)
	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", pendingRow.ID).
		UpdateColumn("claimed_at", nil).Error)
	var sidecarRow types.TaskPendingOp
	require.NoError(t, f.DB.Where("task_type=? AND scope=? AND scope_id=? AND dedup_key=?",
		repository.WikiConflictRetryTaskType, repository.WikiConflictRetryScope, "public-two",
		fmt.Sprintf("op:%d", pendingRow.ID)).First(&sidecarRow).Error)
	var pastState repository.WikiConflictRetryState
	require.NoError(t, json.Unmarshal(sidecarRow.Payload, &pastState))
	pastState.NextEligibleAt = time.Now().UTC().Add(-time.Hour)
	pastBytes, err := json.Marshal(pastState)
	require.NoError(t, err)
	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", sidecarRow.ID).
		Update("payload", pastBytes).Error)

	noModel := &scriptChatModel{fn: func(context.Context, []chat.Message, int) (*types.ChatResponse, error) {
		return nil, errors.New("exhausted conflict op must never invoke model after backoff")
	}}
	svc.kbService = &conflictKBStub{kb: &types.KnowledgeBase{
		ID: "public-two", TenantID: 1, SummaryModelID: "script-model",
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
	}}
	svc.modelService = &conflictModelStub{model: noModel}
	svc.knowledgeRepo = repository.NewKnowledgeRepository(f.DB)
	payloadBytes, err := json.Marshal(WikiIngestPayload{
		TenantID: 1, KnowledgeBaseID: "public-two", KnowledgeID: "public-two-doc",
	})
	require.NoError(t, err)
	ingestTask := asynq.NewTask(types.TypeWikiIngest, payloadBytes)

	redeliveryErr := svc.processWikiIngest(context.Background(), ingestTask)
	require.Error(t, redeliveryErr)
	require.Zero(t, noModel.calls, "re-delivery after failed archive must not call models")
	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", pendingRow.ID).Count(&remaining).Error)
	require.EqualValues(t, 1, remaining)
	require.NoError(t, f.DB.Table("knowledges").Select("pending_subtasks_count").Where("id=?", "public-two-doc").Scan(&subCount).Error)
	require.Equal(t, 1, subCount)

	// Re-deliver once dead-letter insert recovers: stale worker A holding expired claim
	// must NOT archive or finalize after worker B reclaims, and valid re-delivery enters
	// settlement-only terminal path with 0 model calls.
	dlRepo.failInsert = false
	staleCtx := types.WithWikiClaimOwner(context.Background(), 1, "public-two",
		map[int64]time.Time{pendingRow.ID: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)})
	_, staleErr := svc.requeueConflictOps(staleCtx, payload, []WikiPendingOp{op},
		map[string]string{"public-two-doc": "input_snapshot_changed"}, nil)
	require.ErrorIs(t, staleErr, types.ErrWikiClaimChanged)
	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", pendingRow.ID).Count(&remaining).Error)
	require.EqualValues(t, 1, remaining)
	require.NoError(t, f.DB.Table("knowledges").Select("pending_subtasks_count").Where("id=?", "public-two-doc").Scan(&subCount).Error)
	require.Equal(t, 1, subCount)

	require.NoError(t, svc.processWikiIngest(context.Background(), ingestTask))
	require.Zero(t, noModel.calls, "settlement-only archival must not call models")

	require.NoError(t, f.DB.Model(&types.TaskPendingOp{}).Where("id=?", pendingRow.ID).Count(&remaining).Error)
	require.Zero(t, remaining)
	require.NoError(t, f.DB.Table("knowledges").Select("pending_subtasks_count").Where("id=?", "public-two-doc").Scan(&subCount).Error)
	require.Equal(t, 0, subCount)

	dls, _, err := dlRepo.ListByScope(context.Background(), wikiTaskScope, "public-two", "", 10)
	require.NoError(t, err)
	require.Len(t, dls, 1)
	require.Contains(t, dls[0].LastError, repository.WikiConflictExhaustedCode)
	require.Equal(t, repository.WikiMaxConflictRetries+1, dls[0].FailCount)

	// Schedule coalesced deferred follow-up verification.
	require.True(t, svc.scheduleConflictFollowUp(context.Background(), payload, 15*time.Second))
	tasks := queue.snapshot()
	require.NotEmpty(t, tasks)
	require.Equal(t, types.TypeWikiIngest, tasks[0].Type())
	_ = asynq.SkipRetry
}

type conflictKBStub struct {
	interfaces.KnowledgeBaseService
	kb *types.KnowledgeBase
}

func (s *conflictKBStub) GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error) {
	return s.kb, nil
}

type conflictModelStub struct {
	interfaces.ModelService
	model chat.Chat
}

func (s *conflictModelStub) GetChatModel(context.Context, string) (chat.Chat, error) {
	return s.model, nil
}

func TestWikiIngestEarlyConflictBackoff_SkipsModelCalls(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	require.NoError(t, f.DB.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
	require.NoError(t, f.DB.Model(&types.KnowledgeBase{}).Where("id='public-two'").
		Update("indexing_strategy", types.IndexingStrategy{WikiEnabled: true}).Error)

	pendingRepo := repository.NewTaskPendingOpsRepository(f.DB)
	wikiRepo := repository.NewWikiPageRepository(f.DB)
	pages := NewWikiPageService(wikiRepo, nil, nil, nil, nil, nil)
	queue := &dispatchQueue{}
	model := &scriptChatModel{fn: func(context.Context, []chat.Message, int) (*types.ChatResponse, error) {
		return nil, errors.New("must not call model while cooling down")
	}}

	opBytes, err := json.Marshal(WikiPendingOp{Op: WikiOpIngest, KnowledgeID: "public-two-doc", Language: "en"})
	require.NoError(t, err)
	pendingRow := &types.TaskPendingOp{
		TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
		Op: WikiOpIngest, DedupKey: "public-two-doc", Payload: opBytes, EnqueuedAt: time.Now().UTC(),
	}
	require.NoError(t, pendingRepo.Enqueue(context.Background(), pendingRow))

	// Seed active conflict retry state with NextEligibleAt in the future.
	now := time.Now().UTC()
	_, _, err = repository.RecordWikiConflictRetry(
		context.Background(), wikiRepo, 1, "public-two", pendingRow.ID, "public-two-doc",
		"input_snapshot_changed", "rev-1", now,
	)
	require.NoError(t, err)

	svc := &wikiIngestService{
		wikiService:  pages,
		kbService:    &conflictKBStub{kb: &types.KnowledgeBase{ID: "public-two", TenantID: 1, SummaryModelID: "script-model", IndexingStrategy: types.IndexingStrategy{WikiEnabled: true}}},
		modelService: &conflictModelStub{model: model},
		knowledgeSvc: mvpLiveKnowledge{repo: repository.NewKnowledgeRepository(f.DB)},
		pendingRepo:  pendingRepo,
		task:         queue,
	}
	payloadBytes, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
	task := asynq.NewTask(types.TypeWikiIngest, payloadBytes)

	require.NoError(t, svc.processWikiIngest(context.Background(), task))
	require.Zero(t, model.calls, "early re-delivery before NextEligibleAt must not invoke any model")

	// Conflict count must still be 1 (not incremented by early re-delivery).
	_, _, st, err := repository.CheckWikiConflictRetryEligibility(
		context.Background(), wikiRepo, 1, "public-two", pendingRow.ID, now,
	)
	require.NoError(t, err)
	require.NotNil(t, st)
	require.Equal(t, 1, st.ConflictCount)

	// Deferred follow-up must have been enqueued.
	require.Len(t, queue.snapshot(), 1)
}
