package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedCancelSpanRows(t *testing.T, db *gorm.DB) repository.KnowledgeSpanRepository {
	t.Helper()
	repo := repository.NewKnowledgeSpanRepository(db)
	started := time.Now().Add(-5 * time.Second).UTC()
	doneAt := started.Add(time.Second)
	rows := []*types.KnowledgeProcessingSpan{
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "root-1", Name: "knowledge_processing",
			Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "stage", ParentSpanID: "root-1",
			Name: types.StagePostProcess, Kind: types.SpanKindStage, Status: types.SpanStatusRunning,
			StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "summary", ParentSpanID: "stage",
			Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
			Input:  types.JSONMap{"language": "zh-CN"},
			Output: types.JSONMap{"model_id": "summary-model"},
			Metadata: types.JSONMap{
				"ordinary_manual_revision": map[string]any{"version": float64(7), "content_hash": "hash-7"},
			},
			StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "child-open", ParentSpanID: "summary",
			Name: "postprocess.summary.retry", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
			StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "grandchild-open", ParentSpanID: "child-open",
			Name: "postprocess.summary.retry.leaf", Kind: types.SpanKindGeneration,
			Status: types.SpanStatusPending, StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "child-done", ParentSpanID: "summary",
			Name: "postprocess.summary.done", Kind: types.SpanKindSubSpan, Status: types.SpanStatusDone,
			Output: types.JSONMap{"kept": true}, StartedAt: &started, FinishedAt: &doneAt, DurationMs: 1000,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "sibling", ParentSpanID: "stage",
			Name: "postprocess.question", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
			StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 2, SpanID: "root-2", Name: "knowledge_processing",
			Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, StartedAt: &started,
		},
		{
			KnowledgeID: "kid", Attempt: 2, SpanID: "summary-2", ParentSpanID: "root-2",
			Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
			StartedAt: &started,
		},
	}
	for _, row := range rows {
		require.NoError(t, repo.Upsert(context.Background(), row))
	}
	return repo
}

func TestSpanTracker_CancelSpanCancelsSameSpanAndDescendantsOnly(t *testing.T) {
	tracker, db := setupSpanTrackerTest(t)
	ctx := context.Background()
	repo := seedCancelSpanRows(t, db)

	// Pass a stale cached Span (wrong parent/name/start) to prove the
	// persisted row's metadata, input/output and start time win.
	stale := &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary", ParentSpanID: "wrong-parent",
		Name: "wrong-name", Kind: types.SpanKindSubSpan, StartedAt: time.Now(),
	}
	cause := errors.New("snapshot revision changed")
	tracker.CancelSpan(ctx, stale, " INPUT_SNAPSHOT_CHANGED ", "wiki summary superseded", cause)

	target, err := repo.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, types.SpanStatusCancelled, target.Status)
	assert.Equal(t, "INPUT_SNAPSHOT_CHANGED", target.ErrorCode)
	assert.Equal(t, "wiki summary superseded", target.ErrorMessage)
	assert.Equal(t, cause.Error(), target.ErrorDetail)
	assert.Equal(t, "stage", target.ParentSpanID)
	assert.Equal(t, "postprocess.summary", target.Name)
	assert.Equal(t, types.JSONMap{"language": "zh-CN"}, target.Input)
	assert.Equal(t, types.JSONMap{"model_id": "summary-model"}, target.Output)
	assert.Equal(t, types.JSONMap{
		"ordinary_manual_revision": map[string]any{"version": float64(7), "content_hash": "hash-7"},
	}, target.Metadata, "revision metadata must be preserved")
	require.NotNil(t, target.StartedAt)
	assert.WithinDuration(t, time.Now().Add(-5*time.Second), *target.StartedAt, 2*time.Second,
		"original persisted started_at must be preserved")
	assert.GreaterOrEqual(t, target.DurationMs, int64(4000), "duration measured from preserved started_at")
	require.NotNil(t, target.FinishedAt)

	for _, spanID := range []string{"child-open", "grandchild-open"} {
		child, err := repo.GetSpan(ctx, "kid", 1, spanID)
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, types.SpanStatusCancelled, child.Status, "descendant %s must be cancelled", spanID)
		assert.Equal(t, "UPSTREAM_FAILED", child.ErrorCode)
		assert.Contains(t, child.ErrorMessage, "upstream postprocess.summary cancelled (INPUT_SNAPSHOT_CHANGED)")
	}
	doneChild, err := repo.GetSpan(ctx, "kid", 1, "child-done")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusDone, doneChild.Status, "terminal descendants stay untouched")
	assert.Equal(t, "postprocess.summary.done", doneChild.Name)
	for _, untouched := range []struct {
		attempt int
		spanID  string
	}{
		{1, "root-1"}, {1, "stage"}, {1, "sibling"}, {2, "root-2"}, {2, "summary-2"},
	} {
		row, err := repo.GetSpan(ctx, "kid", untouched.attempt, untouched.spanID)
		require.NoError(t, err)
		require.NotNil(t, row)
		assert.Equal(t, types.SpanStatusRunning, row.Status, "span %s must stay running", untouched.spanID)
		assert.Empty(t, row.ErrorCode)
	}
}

func TestSpanTracker_CancelSpanDoesNotRewriteTerminalTargetOrCancelItsChildren(t *testing.T) {
	tracker, db := setupSpanTrackerTest(t)
	ctx := context.Background()
	repo := seedCancelSpanRows(t, db)
	started := time.Now().Add(-5 * time.Second).UTC()
	doneAt := started.Add(time.Second)
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary-done", ParentSpanID: "stage",
		Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusDone,
		Output:    types.JSONMap{"summary": "finished output"},
		Metadata:  types.JSONMap{"revision": "keep"},
		StartedAt: &started, FinishedAt: &doneAt, DurationMs: 1000,
	}))
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary-done-child", ParentSpanID: "summary-done",
		Name: "postprocess.summary.child", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
		StartedAt: &started,
	}))

	span := &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary-done", Name: "postprocess.summary",
		Kind: types.SpanKindSubSpan, StartedAt: time.Now(),
	}
	tracker.CancelSpan(ctx, span, "INPUT_SNAPSHOT_CHANGED", "must not overwrite", errors.New("must not overwrite"))

	target, err := repo.GetSpan(ctx, "kid", 1, "summary-done")
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, types.SpanStatusDone, target.Status)
	assert.Equal(t, types.JSONMap{"summary": "finished output"}, target.Output)
	assert.Equal(t, types.JSONMap{"revision": "keep"}, target.Metadata)
	assert.Empty(t, target.ErrorCode)
	assert.Empty(t, target.ErrorMessage)
	assert.True(t, target.FinishedAt.Equal(doneAt))
	child, err := repo.GetSpan(ctx, "kid", 1, "summary-done-child")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, child.Status,
		"a lost CAS (already-terminal target) must not cancel descendants")
}

func TestSpanTracker_CancelSpanRefusesRootAndMissingRows(t *testing.T) {
	tracker, db := setupSpanTrackerTest(t)
	ctx := context.Background()
	repo := seedCancelSpanRows(t, db)

	// Direct root Span.
	tracker.CancelSpan(ctx, &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root-1", Name: "knowledge_processing",
		Kind: types.SpanKindRoot, StartedAt: time.Now(),
	}, "INPUT_SNAPSHOT_CHANGED", "root refused", errors.New("root refused"))
	// Cached Span claims subspan but persisted row is the root.
	tracker.CancelSpan(ctx, &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root-1", Name: "fake",
		Kind: types.SpanKindSubSpan, StartedAt: time.Now(),
	}, "INPUT_SNAPSHOT_CHANGED", "root refused", errors.New("root refused"))
	// Missing row must fail closed: no fabricated row and no descendant sweep.
	tracker.CancelSpan(ctx, &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "missing", Name: "postprocess.summary",
		Kind: types.SpanKindSubSpan, StartedAt: time.Now(),
	}, "INPUT_SNAPSHOT_CHANGED", "missing refused", errors.New("missing refused"))

	root, err := repo.GetSpan(ctx, "kid", 1, "root-1")
	require.NoError(t, err)
	require.NotNil(t, root)
	assert.Equal(t, types.SpanStatusRunning, root.Status)
	assert.Empty(t, root.ErrorCode)
	stage, err := repo.GetSpan(ctx, "kid", 1, "stage")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, stage.Status)
	summary, err := repo.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, summary.Status, "unrelated open summary must not be cancelled")
	missing, err := repo.GetSpan(ctx, "kid", 1, "missing")
	require.NoError(t, err)
	assert.Nil(t, missing)
}

type cancelSpanFaultRepo struct {
	repository.KnowledgeSpanRepository
	getErr          error
	casCalls        int
	descendantCalls int
}

func (r *cancelSpanFaultRepo) GetSpan(
	ctx context.Context, knowledgeID string, attempt int, spanID string,
) (*types.KnowledgeProcessingSpan, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return r.KnowledgeSpanRepository.GetSpan(ctx, knowledgeID, attempt, spanID)
}

func (r *cancelSpanFaultRepo) CancelOpenSpanByID(
	ctx context.Context, knowledgeID string, attempt int, spanID,
	errorCode, errorMessage, errorDetail string, finishedAt time.Time, durationMs int64,
) (int64, error) {
	r.casCalls++
	return r.KnowledgeSpanRepository.CancelOpenSpanByID(ctx, knowledgeID, attempt, spanID,
		errorCode, errorMessage, errorDetail, finishedAt, durationMs)
}

func (r *cancelSpanFaultRepo) CancelDescendants(
	ctx context.Context, knowledgeID string, attempt int, parentSpanID, reason string,
) (int64, error) {
	r.descendantCalls++
	return r.KnowledgeSpanRepository.CancelDescendants(ctx, knowledgeID, attempt, parentSpanID, reason)
}

func TestSpanTracker_CancelSpanFailsClosedWhenRowCannotBeRead(t *testing.T) {
	_, db := setupSpanTrackerTest(t)
	ctx := context.Background()
	base := repository.NewKnowledgeSpanRepository(db)
	seedCancelSpanRows(t, db)
	fault := &cancelSpanFaultRepo{KnowledgeSpanRepository: base, getErr: errors.New("db read failed")}
	tracker := NewSpanTracker(fault, nil)

	tracker.CancelSpan(ctx, &Span{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary", Name: "postprocess.summary",
		Kind: types.SpanKindSubSpan, StartedAt: time.Now(),
	}, "INPUT_SNAPSHOT_CHANGED", "must not write", errors.New("must not write"))

	assert.Zero(t, fault.casCalls, "must not attempt CAS without a readable persisted row")
	assert.Zero(t, fault.descendantCalls, "must not cascade without a readable persisted row")
	target, err := base.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, types.SpanStatusRunning, target.Status)
	assert.Empty(t, target.ErrorCode)
	child, err := base.GetSpan(ctx, "kid", 1, "child-open")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, child.Status)
}

type cancelSpanRaceRepo struct {
	repository.KnowledgeSpanRepository
	read    chan struct{}
	release chan struct{}
}

func (r *cancelSpanRaceRepo) GetSpan(
	ctx context.Context, knowledgeID string, attempt int, spanID string,
) (*types.KnowledgeProcessingSpan, error) {
	row, err := r.KnowledgeSpanRepository.GetSpan(ctx, knowledgeID, attempt, spanID)
	select {
	case r.read <- struct{}{}:
	default:
	}
	<-r.release
	return row, err
}

// EndSpan completing between CancelSpan's read and its CAS must win: the CAS
// sees a terminal row, reports zero affected, and the descendants stay open.
func TestSpanTracker_CancelSpanConcurrentEndSpanWinsWithoutCancellingChildren(t *testing.T) {
	_, db := setupSpanTrackerTest(t)
	ctx := context.Background()
	base := repository.NewKnowledgeSpanRepository(db)
	seedCancelSpanRows(t, db)
	race := &cancelSpanRaceRepo{
		KnowledgeSpanRepository: base,
		read:                    make(chan struct{}, 1),
		release:                 make(chan struct{}),
	}
	tracker := NewSpanTracker(race, nil)
	summary, err := base.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, summary)
	started := time.Time{}
	if summary.StartedAt != nil {
		started = *summary.StartedAt
	}
	span := &Span{
		KnowledgeID: "kid", Attempt: summary.Attempt, SpanID: summary.SpanID,
		ParentSpanID: summary.ParentSpanID, Name: summary.Name, Kind: summary.Kind,
		StartedAt: started,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		tracker.CancelSpan(ctx, span, "INPUT_SNAPSHOT_CHANGED", "lost race",
			errors.New("lost race"))
	}()
	<-race.read
	// Concurrent completion lands on the real repository after CancelSpan
	// read the open snapshot but before its CAS.
	doneAt := time.Now()
	res := db.Model(&types.KnowledgeProcessingSpan{}).
		Where("knowledge_id = ? AND attempt = ? AND span_id = ?", summary.KnowledgeID, summary.Attempt, summary.SpanID).
		Updates(map[string]any{
			"status":      types.SpanStatusDone,
			"output":      `{"summary":"completed concurrently"}`,
			"finished_at": doneAt,
		})
	require.NoError(t, res.Error)
	require.EqualValues(t, 1, res.RowsAffected)
	close(race.release)
	<-done

	target, err := base.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, target)
	assert.Equal(t, types.SpanStatusDone, target.Status, "terminal completion must never be overwritten")
	assert.Equal(t, types.JSONMap{"summary": "completed concurrently"}, target.Output)
	assert.Empty(t, target.ErrorCode)
	assert.Equal(t, types.JSONMap{
		"ordinary_manual_revision": map[string]any{"version": float64(7), "content_hash": "hash-7"},
	}, target.Metadata)
	child, err := base.GetSpan(ctx, "kid", 1, "child-open")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, child.Status,
		"CAS=0 must not cancel descendants of a concurrently completed span")
}
