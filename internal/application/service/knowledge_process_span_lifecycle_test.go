package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func manualReparseKnowledge() *types.Knowledge {
	return manualReparseKnowledgeWithContent("# manual body")
}

func manualReparseKnowledgeWithContent(content string) *types.Knowledge {
	k := &types.Knowledge{
		ID: "knowledge-1", TenantID: 7, KnowledgeBaseID: "kb-1",
		Type: types.KnowledgeTypeManual, ParseStatus: types.ParseStatusCompleted,
		EnableStatus: "enabled",
	}
	_ = k.SetManualMetadata(
		types.NewManualKnowledgeMetadata(content, types.ManualKnowledgeStatusPublish, 1),
	)
	return k
}

type manualLifecycleTaskQueue struct {
	interfaces.TaskEnqueuer
	tasks []*asynq.Task
	err   error
}

func (q *manualLifecycleTaskQueue) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	if q.err != nil {
		return nil, q.err
	}
	cp := asynq.NewTask(task.Type(), append([]byte(nil), task.Payload()...))
	q.tasks = append(q.tasks, cp)
	return &asynq.TaskInfo{ID: "task-1", Queue: types.QueueDefault, Type: task.Type()}, nil
}

type manualLifecycleRepo struct {
	interfaces.KnowledgeRepository
	knowledge       *types.Knowledge
	updateCalls     int
	columnCalls     int
	updateErr       error
	columnErr       error
	emptyColumnFail bool
}

func (r *manualLifecycleRepo) GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error) {
	cp := *r.knowledge
	return &cp, nil
}

func (r *manualLifecycleRepo) LoadPersonalReparseMetadata(
	context.Context, string,
) (*repository.PersonalReparseMetadata, error) {
	return &repository.PersonalReparseMetadata{}, nil
}

func (r *manualLifecycleRepo) UpdateKnowledge(_ context.Context, k *types.Knowledge) error {
	r.updateCalls++
	if r.updateErr != nil {
		return r.updateErr
	}
	cp := *k
	r.knowledge = &cp
	return nil
}

func (r *manualLifecycleRepo) UpdateKnowledgeColumn(_ context.Context, _ string, _ string, _ interface{}) error {
	r.columnCalls++
	return r.columnErr
}

func (r *manualLifecycleRepo) UpdateKnowledgeColumns(
	_ context.Context, _ string, values map[string]interface{},
) error {
	r.columnCalls++
	if r.emptyColumnFail {
		return errors.New("columns write failed")
	}
	for key, value := range values {
		switch key {
		case "parse_status":
			if v, ok := value.(string); ok {
				r.knowledge.ParseStatus = v
			}
		case "error_message":
			if v, ok := value.(string); ok {
				r.knowledge.ErrorMessage = v
			}
		}
	}
	return nil
}

type manualLifecycleTenantRepo struct {
	interfaces.TenantRepository
	tenant *types.Tenant
	err    error
}

func (r *manualLifecycleTenantRepo) GetTenantByID(context.Context, uint64) (*types.Tenant, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.tenant, nil
}

func (r *manualLifecycleTenantRepo) AdjustStorageUsed(context.Context, uint64, int64) error {
	return nil
}

func manualLifecycleContext(t *testing.T) context.Context {
	t.Helper()
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(7))
	ctx, err := access.WithKBTaskWrite(ctx, &types.KnowledgeBase{ID: "kb-1", TenantID: 7}, 7)
	require.NoError(t, err)
	return ctx
}

func decodeEnqueuedManualPayload(t *testing.T, task *asynq.Task) types.ManualProcessPayload {
	t.Helper()
	require.Equal(t, types.TypeManualProcess, task.Type())
	var payload types.ManualProcessPayload
	require.NoError(t, json.Unmarshal(task.Payload(), &payload))
	return payload
}

func TestManualReparseDoesNotPreopenAttemptAndWorkerOpensStampedRoot(t *testing.T) {
	ctx := manualLifecycleContext(t)
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	knowledge := manualReparseKnowledgeWithContent(" \n\t ")
	repo := &manualLifecycleRepo{knowledge: knowledge}
	queue := &manualLifecycleTaskQueue{}
	chunkRepo := &manualLifecycleChunkRepo{}
	svc := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7}},
		task:        queue,
		spanTracker: tracker,
		tenantRepo: &manualLifecycleTenantRepo{
			tenant: &types.Tenant{ID: 7, Status: "active", RetrieverEngines: types.RetrieverEngines{}},
		},
		chunkService: manualLifecycleChunkService{repo: chunkRepo},
		chunkRepo:    chunkRepo,
		graphEngine:  manualLifecycleGraphEngine{},
	}

	got, err := svc.ReparseKnowledge(ctx, knowledge.ID, nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, types.ParseStatusPending, got.ParseStatus)
	require.Len(t, queue.tasks, 1)
	payload := decodeEnqueuedManualPayload(t, queue.tasks[0])
	assert.Equal(t, knowledge.ID, payload.KnowledgeID)
	assert.True(t, payload.NeedCleanup)
	assert.Equal(t, 0, tracker.LatestAttempt(ctx, knowledge.ID),
		"manual reparse must not pre-open a root that the worker will never adopt")
	var rows int64
	require.NoError(t, db.Table("knowledge_processing_spans").
		Where("knowledge_id = ?", knowledge.ID).Count(&rows).Error)
	assert.Zero(t, rows)

	// Worker delivery opens exactly one fresh attempt and closes it failed
	// for the empty-content terminal branch (no stranded running root).
	require.NoError(t, svc.ProcessManualUpdate(ctx, asynq.NewTask(types.TypeManualProcess, queue.tasks[0].Payload())))
	require.Equal(t, 1, tracker.LatestAttempt(ctx, knowledge.ID))
	status, code, message := rootSpan(t, db, knowledge.ID, 1)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "MANUAL_PROCESSING_FAILED", code)
	assert.Equal(t, "manual knowledge content is empty", message)
	assert.Equal(t, types.ParseStatusFailed, repo.knowledge.ParseStatus)

	// A second worker delivery gets a fresh attempt number (no untrusted
	// LatestAttempt adoption and no N/N+1 stranded gap).
	require.NoError(t, svc.ProcessManualUpdate(ctx, asynq.NewTask(types.TypeManualProcess, queue.tasks[0].Payload())))
	require.Equal(t, 2, tracker.LatestAttempt(ctx, knowledge.ID))
	status2, code2, _ := rootSpan(t, db, knowledge.ID, 2)
	assert.Equal(t, types.SpanStatusFailed, status2)
	assert.Equal(t, "MANUAL_PROCESSING_FAILED", code2)
}

func TestManualReparseEnqueueFailureLeavesNoOpenRoot(t *testing.T) {
	ctx := manualLifecycleContext(t)
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	knowledge := manualReparseKnowledge()
	repo := &manualLifecycleRepo{knowledge: knowledge}
	svc := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7}},
		task:        &manualLifecycleTaskQueue{err: errors.New("queue unavailable")},
		spanTracker: tracker,
	}

	got, err := svc.ReparseKnowledge(ctx, knowledge.ID, nil)
	require.Error(t, err)
	require.NotNil(t, got)
	assert.Equal(t, types.ParseStatusFailed, got.ParseStatus)
	assert.Equal(t, 0, tracker.LatestAttempt(ctx, knowledge.ID))
	var rows int64
	require.NoError(t, db.Table("knowledge_processing_spans").
		Where("knowledge_id = ?", knowledge.ID).Count(&rows).Error)
	assert.Zero(t, rows, "failed manual reparse enqueue must not strand a pre-opened root")
}

type manualLifecycleChunkRepo struct {
	interfaces.ChunkRepository
	listCalls   int
	deleteCalls int
	deleteErr   error
}

func (r *manualLifecycleChunkRepo) DeleteChunksByKnowledgeID(context.Context, uint64, string) error {
	r.deleteCalls++
	return r.deleteErr
}

func (r *manualLifecycleChunkRepo) ListImageInfoByKnowledgeIDs(
	context.Context, uint64, []string,
) ([]interfaces.ChunkImageInfo, error) {
	r.listCalls++
	return nil, nil
}

type manualLifecycleChunkService struct {
	interfaces.ChunkService
	repo interfaces.ChunkRepository
}

func (s manualLifecycleChunkService) GetRepository() interfaces.ChunkRepository { return s.repo }

type manualLifecycleGraphEngine struct {
	interfaces.RetrieveGraphRepository
}

func (manualLifecycleGraphEngine) DelGraph(context.Context, []types.NameSpace) error { return nil }

func TestProcessManualUpdateCleanupFailureClosesAttemptRoot(t *testing.T) {
	ctx := manualLifecycleContext(t)
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	knowledge := manualReparseKnowledge()
	knowledge.ParseStatus = types.ParseStatusPending
	knowledge.StorageSize = 10
	repo := &manualLifecycleRepo{knowledge: knowledge}
	chunkRepo := &manualLifecycleChunkRepo{deleteErr: errors.New("chunk delete failed")}
	svc := &knowledgeService{
		repo:         repo,
		kbService:    &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7}},
		spanTracker:  tracker,
		tenantRepo:   &manualLifecycleTenantRepo{tenant: &types.Tenant{ID: 7, Status: "active"}},
		chunkService: manualLifecycleChunkService{repo: chunkRepo},
		chunkRepo:    chunkRepo,
		graphEngine:  manualLifecycleGraphEngine{},
	}
	body, err := json.Marshal(types.ManualProcessPayload{
		TenantID: 7, KnowledgeID: knowledge.ID, KnowledgeBaseID: "kb-1",
		Content: "new body", NeedCleanup: true, ManualVersion: 1,
	})
	require.NoError(t, err)

	require.NoError(t, svc.ProcessManualUpdate(ctx, asynq.NewTask(types.TypeManualProcess, body)))
	require.Equal(t, 1, tracker.LatestAttempt(ctx, knowledge.ID))
	status, code, message := rootSpan(t, db, knowledge.ID, 1)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "MANUAL_CLEANUP_FAILED", code)
	assert.Contains(t, message, "cleanup")
	assert.Equal(t, types.ParseStatusFailed, repo.knowledge.ParseStatus)
	assert.Equal(t, 1, chunkRepo.listCalls, "cleanup ran and stopped at the failing chunk delete")
	assert.Equal(t, 1, chunkRepo.deleteCalls)
}

func TestProcessManualUpdateTriggerErrorClosesAttemptAndNextDeliveryOpensNext(t *testing.T) {
	ctx := manualLifecycleContext(t)
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	knowledge := manualReparseKnowledge()
	knowledge.ParseStatus = types.ParseStatusPending
	repo := &manualLifecycleRepo{knowledge: knowledge, emptyColumnFail: true}
	svc := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 7}},
		spanTracker: tracker,
		tenantRepo:  &manualLifecycleTenantRepo{tenant: &types.Tenant{ID: 7, Status: "active"}},
	}
	body, err := json.Marshal(types.ManualProcessPayload{
		TenantID: 7, KnowledgeID: knowledge.ID, KnowledgeBaseID: "kb-1",
		Content: "   ", NeedCleanup: false, ManualVersion: 1,
	})
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeManualProcess, body)

	err = svc.ProcessManualUpdate(ctx, task)
	require.ErrorContains(t, err, "columns write failed")
	require.Equal(t, 1, tracker.LatestAttempt(ctx, knowledge.ID))
	status, code, message := rootSpan(t, db, knowledge.ID, 1)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "MANUAL_PROCESSING_FAILED", code)
	assert.Contains(t, message, "columns write failed")

	// Simulate asynq retry: it is a new delivery with no attempt in the
	// manual payload, so it allocates attempt 2; attempt 1 is already closed.
	repo.emptyColumnFail = false
	require.NoError(t, svc.ProcessManualUpdate(ctx, task))
	require.Equal(t, 2, tracker.LatestAttempt(ctx, knowledge.ID))
	status2, code2, message2 := rootSpan(t, db, knowledge.ID, 2)
	assert.Equal(t, types.SpanStatusFailed, status2)
	assert.Equal(t, "MANUAL_PROCESSING_FAILED", code2)
	assert.Equal(t, "manual knowledge content is empty", message2)
}

func TestReparseKnowledgeFileEnqueueFailureClosesFreshRoot(t *testing.T) {
	h := newReparseHarness(t, types.ParseStatusCompleted)
	h.tasks.err = errors.New("queue unavailable")
	realDB := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, realDB.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(realDB), nil)
	h.svc.spanTracker = tracker

	got, err := h.svc.ReparseKnowledge(h.ctx, h.original.ID, nil)
	require.Error(t, err)
	require.NotNil(t, got)
	require.Equal(t, 1, tracker.LatestAttempt(h.ctx, h.original.ID))
	status, code, _ := rootSpan(t, realDB, h.original.ID, 1)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "TASK_ENQUEUE_FAILED", code)
}

// --- Summary snapshot supersession classification ---

type summaryCancelRepo struct {
	*summaryColumnsRepo
	version    string
	beginErr   error
	beginCalls int
}

func (r *summaryCancelRepo) KnowledgeDerivedVersion(context.Context, string) (string, bool, error) {
	return r.version, true, nil
}

func (r *summaryCancelRepo) BeginKnowledgeDerivedWrite(
	ctx context.Context,
	_ string,
	_ uint64,
	_ string,
	_ func(context.Context, *types.DataSource) (context.Context, error),
) (context.Context, bool, error) {
	r.beginCalls++
	return ctx, true, r.beginErr
}

func setupSummarySpanAttempt(
	t *testing.T,
) (SpanTracker, repository.KnowledgeSpanRepository, context.Context, int) {
	t.Helper()
	spanDB := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, spanDB.Exec(spanTrackerTestDDL).Error)
	base := repository.NewKnowledgeSpanRepository(spanDB)
	ctx := context.Background()
	// Seed historical failed rows for an older attempt: summary cancellation
	// must never rewrite them.
	oldStart := time.Now().Add(-time.Hour)
	require.NoError(t, base.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "k-1", Attempt: 1, SpanID: "historical-root", Name: "knowledge_processing",
		Kind: types.SpanKindRoot, Status: types.SpanStatusFailed,
		ErrorCode: "OLD_FAILURE", ErrorMessage: "historical failure", StartedAt: &oldStart,
	}))
	require.NoError(t, base.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "k-1", Attempt: 1, SpanID: "historical-summary", ParentSpanID: "historical-root",
		Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusFailed,
		ErrorCode: "SUMMARY_FAILED", ErrorMessage: "historical summary failure",
		Metadata: types.JSONMap{"historical": true}, StartedAt: &oldStart,
	}))
	tracker := NewSpanTracker(base, nil)
	_, attempt, err := tracker.OpenAttempt(ctx, "k-1", "")
	require.NoError(t, err)
	require.Equal(t, 2, attempt, "current attempt must follow the historical attempt")
	post := tracker.BeginStage(ctx, "k-1", attempt, types.StagePostProcess, types.JSONMap{"chunks_total": 1})
	require.NotNil(t, post)
	tracker.EndSpan(ctx, post, types.JSONMap{"enqueued_summary": true})
	return tracker, base, ctx, attempt
}

func payloadWithSourceVersion(t *testing.T, version string, attempt int) *asynq.Task {
	t.Helper()
	body, err := json.Marshal(types.SummaryGenerationPayload{
		TenantID: 1, KnowledgeID: "k-1", KnowledgeBaseID: "kb-1",
		Attempt: attempt, SourceVersion: version,
	})
	require.NoError(t, err)
	return asynq.NewTask(types.TypeSummaryGeneration, body)
}

func TestProcessSummaryTypedSnapshotSupersessionCancelsSummarySpanOnly(t *testing.T) {
	for _, tc := range []struct {
		name            string
		cause           error
		expectSkipRetry bool
	}{
		{"derived-write-rejected", repository.ErrDerivedWriteRejected, true},
		{"wiki-inputs-changed", repository.ErrWikiMCPInputsChanged, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker, spanRepo, ctx, attempt := setupSummarySpanAttempt(t)
			summaryRepo := &summaryCancelRepo{
				summaryColumnsRepo: &summaryColumnsRepo{t: t, knowledge: summaryKnowledge()},
				version:            "v1",
				beginErr:           tc.cause,
			}
			svc := &knowledgeService{
				repo:         summaryRepo,
				kbService:    &reparseFailureKBService{kb: summaryKB()},
				chunkService: &wikiEnqueueFailureChunkService{},
				spanTracker:  tracker,
			}
			err := svc.ProcessSummaryGeneration(ctx, payloadWithSourceVersion(t, "v1", attempt))
			require.ErrorIs(t, err, tc.cause)
			if tc.expectSkipRetry {
				assert.ErrorIs(t, err, asynq.SkipRetry)
			} else {
				assert.NotErrorIs(t, err, asynq.SkipRetry,
					"typed wiki snapshot stay-on-same-payload semantics are preserved")
			}
			require.Equal(t, 1, summaryRepo.beginCalls)

			rows, listErr := spanRepo.ListByAttempt(ctx, "k-1", attempt)
			require.NoError(t, listErr)
			var summary *types.KnowledgeProcessingSpan
			var root *types.KnowledgeProcessingSpan
			for i := range rows {
				switch {
				case rows[i].Kind == types.SpanKindRoot:
					root = &rows[i]
				case rows[i].Name == "postprocess.summary" && rows[i].Kind == types.SpanKindSubSpan:
					summary = &rows[i]
				}
			}
			require.NotNil(t, summary, "summary subspan must exist")
			assert.Equal(t, types.SpanStatusCancelled, summary.Status)
			assert.Equal(t, "INPUT_SNAPSHOT_CHANGED", summary.ErrorCode)
			assert.Equal(t, tc.cause.Error(), summary.ErrorMessage)
			assert.Equal(t, "", summary.Input["language"])
			require.NotNil(t, summary.StartedAt)
			require.NotNil(t, summary.FinishedAt)
			require.NotNil(t, root)
			assert.Equal(t, types.SpanStatusRunning, root.Status, "summary cancellation must not finalize the root")
			assert.Empty(t, root.ErrorCode)

			oldRows, listErr := spanRepo.ListByAttempt(ctx, "k-1", 1)
			require.NoError(t, listErr)
			require.Len(t, oldRows, 2)
			var oldSummary *types.KnowledgeProcessingSpan
			for i := range oldRows {
				assert.NotEqual(t, "INPUT_SNAPSHOT_CHANGED", oldRows[i].ErrorCode,
					"historical failed row must never be rewritten")
				if oldRows[i].Name == "postprocess.summary" {
					oldSummary = &oldRows[i]
				}
			}
			require.NotNil(t, oldSummary)
			assert.Equal(t, types.SpanStatusFailed, oldSummary.Status)
			assert.Equal(t, "SUMMARY_FAILED", oldSummary.ErrorCode)
			assert.Equal(t, types.JSONMap{"historical": true}, oldSummary.Metadata)
		})
	}
}

func TestProcessSummaryNonTypedFailureRemainsFailedSummarySpan(t *testing.T) {
	tracker, spanRepo, ctx, attempt := setupSummarySpanAttempt(t)
	summaryRepo := &summaryCancelRepo{
		summaryColumnsRepo: &summaryColumnsRepo{t: t, knowledge: summaryKnowledge()},
		version:            "v1",
		beginErr:           errors.New("provider outage"),
	}
	svc := &knowledgeService{
		repo:         summaryRepo,
		kbService:    &reparseFailureKBService{kb: summaryKB()},
		chunkService: &wikiEnqueueFailureChunkService{},
		spanTracker:  tracker,
	}
	err := svc.ProcessSummaryGeneration(ctx, payloadWithSourceVersion(t, "v1", attempt))
	require.ErrorContains(t, err, "provider outage")
	require.NotErrorIs(t, err, asynq.SkipRetry)
	rows, listErr := spanRepo.ListByAttempt(ctx, "k-1", attempt)
	require.NoError(t, listErr)
	var summary *types.KnowledgeProcessingSpan
	var root *types.KnowledgeProcessingSpan
	for i := range rows {
		switch {
		case rows[i].Kind == types.SpanKindRoot:
			root = &rows[i]
		case rows[i].Name == "postprocess.summary" && rows[i].Kind == types.SpanKindSubSpan:
			summary = &rows[i]
		}
	}
	require.NotNil(t, summary)
	assert.Equal(t, types.SpanStatusFailed, summary.Status)
	assert.Equal(t, "SUMMARY_FAILED", summary.ErrorCode)
	require.NotNil(t, root)
	assert.Equal(t, types.SpanStatusRunning, root.Status)
}

// --- processChunks acknowledged failure root closure ---

type quotaTenantRepo struct {
	interfaces.TenantRepository
	tenant *types.Tenant
	err    error
}

func (r *quotaTenantRepo) GetTenantByID(context.Context, uint64) (*types.Tenant, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.tenant, nil
}

func (r *quotaTenantRepo) AdjustStorageUsed(context.Context, uint64, int64) error {
	return nil
}

func TestProcessChunksQuotaAndTenantRefetchAckFailuresCloseRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		repo func(*types.Tenant) interfaces.TenantRepository
		code string
	}{
		{
			name: "tenant refetch fails",
			repo: func(*types.Tenant) interfaces.TenantRepository {
				return &quotaTenantRepo{err: errors.New("tenant store unavailable")}
			},
			code: "STORAGE_QUOTA_CHECK_FAILED",
		},
		{
			name: "storage quota exceeded",
			repo: func(t *types.Tenant) interfaces.TenantRepository {
				cp := *t
				cp.StorageUsed = cp.StorageQuota + 1
				return &quotaTenantRepo{tenant: &cp}
			},
			code: "STORAGE_QUOTA_EXCEEDED",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			knowledge := processingKnowledge()
			svc, repo, kb, ctx := newIndexingHarness(knowledge, nil, newAttemptTracker())
			db := setupKnowledgeSharedAccessDB(t)
			require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
			realTracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
			svc.spanTracker = realTracker
			baseTenant, ok := ctx.Value(types.TenantInfoContextKey).(*types.Tenant)
			require.True(t, ok)
			_, attempt, err := realTracker.OpenAttempt(ctx, knowledge.ID, "")
			require.NoError(t, err)
			tenant := &types.Tenant{
				ID: 1, Status: "active", StorageQuota: 100, StorageUsed: 0,
				RetrieverEngines: baseTenant.RetrieverEngines,
			}
			ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
			ctx = withAttempt(ctx, attempt)
			svc.tenantRepo = tc.repo(tenant)

			require.NoError(t, svc.processChunks(ctx, kb, knowledge, []types.ParsedChunk{
				{Content: "alpha text", Seq: 0, Start: 0, End: 10},
			}))
			status, code, _ := rootSpan(t, db, knowledge.ID, attempt)
			assert.Equal(t, types.SpanStatusFailed, status)
			assert.Equal(t, tc.code, code)
			require.NotEmpty(t, repo.updates)
			assert.Equal(t, types.ParseStatusFailed, repo.updates[len(repo.updates)-1].ParseStatus)
		})
	}
}

// --- legacy processDocument early failure closure ---

func TestProcessDocumentValidationFailureClosesLegacyFallbackRoot(t *testing.T) {
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	knowledge := processingKnowledge()
	knowledge.ParseStatus = types.ParseStatusPending
	knowledge.FilePath = "file.md"
	knowledge.FileName = "a.png"
	knowledge.FileType = "png"
	repo := &embedFailureKnowledgeRepo{knowledge: knowledge}
	svc := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 1}},
		tenantRepo:  &quotaTenantRepo{tenant: &types.Tenant{ID: 1, Status: "active"}},
		spanTracker: tracker,
	}
	body, err := json.Marshal(types.DocumentProcessPayload{
		TenantID: 1, KnowledgeID: knowledge.ID, KnowledgeBaseID: "kb-1",
		FilePath: "file.md", FileName: "a.png", FileType: "png",
		Attempt: 0, EnableMultimodel: false,
	})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessDocument(context.Background(), asynq.NewTask(types.TypeDocumentProcess, body)))
	require.Equal(t, 1, tracker.LatestAttempt(context.Background(), knowledge.ID))
	status, code, _ := rootSpan(t, db, knowledge.ID, 1)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "DOCUMENT_VALIDATION_FAILED", code)
	assert.Equal(t, types.ParseStatusFailed, repo.knowledge.ParseStatus)
}

func TestProcessDocumentStampedValidationFailureClosesAttemptRoot(t *testing.T) {
	db := setupKnowledgeSharedAccessDB(t)
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), nil)
	ctx := context.Background()
	_, attempt, err := tracker.OpenAttempt(ctx, "k-1", "")
	require.NoError(t, err)
	knowledge := processingKnowledge()
	knowledge.ParseStatus = types.ParseStatusPending
	knowledge.FileName = "a.png"
	knowledge.FileType = "png"
	repo := &embedFailureKnowledgeRepo{knowledge: knowledge}
	svc := &knowledgeService{
		repo:        repo,
		kbService:   &reparseFailureKBService{kb: &types.KnowledgeBase{ID: "kb-1", TenantID: 1}},
		tenantRepo:  &quotaTenantRepo{tenant: &types.Tenant{ID: 1, Status: "active"}},
		spanTracker: tracker,
	}
	body, err := json.Marshal(types.DocumentProcessPayload{
		TenantID: 1, KnowledgeID: knowledge.ID, KnowledgeBaseID: "kb-1",
		FilePath: "file.md", FileName: "a.png", FileType: "png",
		Attempt: attempt, EnableMultimodel: false,
	})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessDocument(ctx, asynq.NewTask(types.TypeDocumentProcess, body)))
	require.Equal(t, attempt, tracker.LatestAttempt(ctx, knowledge.ID),
		"stamped validation failure must close its attempt without opening another")
	status, code, _ := rootSpan(t, db, knowledge.ID, attempt)
	assert.Equal(t, types.SpanStatusFailed, status)
	assert.Equal(t, "DOCUMENT_VALIDATION_FAILED", code)
	assert.Equal(t, types.ParseStatusFailed, repo.knowledge.ParseStatus)
}
