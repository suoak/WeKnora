package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKnowledgeSpanRepo_CancelOpenSpanByIDPreservesContentAndTiming(t *testing.T) {
	repo, _ := setupSpanTestRepo(t)
	ctx := context.Background()
	started := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	root := &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root", Name: "knowledge_processing",
		Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, StartedAt: &started,
	}
	summary := &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary", ParentSpanID: "root",
		Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
		Input:     types.JSONMap{"language": "zh-CN"},
		Output:    types.JSONMap{"partial": true},
		Metadata:  types.JSONMap{"ordinary_manual_revision": map[string]any{"version": 3, "content_hash": "abc"}},
		StartedAt: &started,
	}
	require.NoError(t, repo.Upsert(ctx, root))
	require.NoError(t, repo.Upsert(ctx, summary))
	before, err := repo.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, before)

	finished := started.Add(1500 * time.Millisecond)
	affected, err := repo.CancelOpenSpanByID(ctx, "kid", 1, "summary",
		"INPUT_SNAPSHOT_CHANGED", "inputs changed", "detail text", finished, 1500)
	require.NoError(t, err)
	require.EqualValues(t, 1, affected)

	got, err := repo.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, types.SpanStatusCancelled, got.Status)
	assert.Equal(t, "INPUT_SNAPSHOT_CHANGED", got.ErrorCode)
	assert.Equal(t, "inputs changed", got.ErrorMessage)
	assert.Equal(t, "detail text", got.ErrorDetail)
	assert.Equal(t, int64(1500), got.DurationMs)
	require.NotNil(t, got.FinishedAt)
	assert.True(t, got.FinishedAt.Equal(finished))
	require.NotNil(t, got.StartedAt)
	assert.True(t, got.StartedAt.Equal(started), "original started_at must be preserved")
	assert.Equal(t, types.JSONMap{"language": "zh-CN"}, got.Input)
	assert.Equal(t, types.JSONMap{"partial": true}, got.Output)
	assert.Equal(t, before.Metadata, got.Metadata, "persisted revision metadata must survive cancellation")

	rootAfter, err := repo.GetSpan(ctx, "kid", 1, "root")
	require.NoError(t, err)
	require.NotNil(t, rootAfter)
	assert.Equal(t, types.SpanStatusRunning, rootAfter.Status, "root must not be finalized")
}

func TestKnowledgeSpanRepo_CancelOpenSpanByIDRefusesTerminalRootAndMissingRows(t *testing.T) {
	repo, _ := setupSpanTestRepo(t)
	ctx := context.Background()
	started := time.Now().Add(-time.Second)
	now := time.Now()
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root", Name: "knowledge_processing",
		Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, StartedAt: &started,
	}))
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "done", ParentSpanID: "root",
		Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusDone,
		Output:    types.JSONMap{"summary": "kept"},
		Metadata:  types.JSONMap{"revision": 2},
		StartedAt: &started, FinishedAt: &now, DurationMs: 1000,
	}))
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "cancelled", ParentSpanID: "root",
		Name: "postprocess.question", Kind: types.SpanKindSubSpan, Status: types.SpanStatusCancelled,
		ErrorCode: "OLD", ErrorMessage: "old reason", StartedAt: &started,
	}))
	doneBefore, err := repo.GetSpan(ctx, "kid", 1, "done")
	require.NoError(t, err)
	require.NotNil(t, doneBefore)

	for _, spanID := range []string{"done", "cancelled", "root", "missing"} {
		affected, err := repo.CancelOpenSpanByID(ctx, "kid", 1, spanID,
			"INPUT_SNAPSHOT_CHANGED", "overwrite attempt", "detail", now, 1)
		require.NoError(t, err)
		assert.Zero(t, affected, "span %s must not be rewritten", spanID)
	}
	done, err := repo.GetSpan(ctx, "kid", 1, "done")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusDone, done.Status)
	assert.Equal(t, types.JSONMap{"summary": "kept"}, done.Output)
	assert.Equal(t, doneBefore.Metadata, done.Metadata, "terminal persisted metadata must remain unchanged")
	assert.Empty(t, done.ErrorCode)
	cancelled, err := repo.GetSpan(ctx, "kid", 1, "cancelled")
	require.NoError(t, err)
	assert.Equal(t, "OLD", cancelled.ErrorCode)
	assert.Equal(t, "old reason", cancelled.ErrorMessage)
	root, err := repo.GetSpan(ctx, "kid", 1, "root")
	require.NoError(t, err)
	assert.Equal(t, types.SpanStatusRunning, root.Status)
	missing, err := repo.GetSpan(ctx, "kid", 1, "missing")
	require.NoError(t, err)
	assert.Nil(t, missing, "CAS must never fabricate a row")
}

func TestKnowledgeSpanRepo_CancelOpenSpanByIDConcurrentCASHasSingleWinner(t *testing.T) {
	repo, db := setupSpanTestRepo(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	started := time.Now().Add(-time.Second)
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root", Name: "knowledge_processing",
		Kind: types.SpanKindRoot, Status: types.SpanStatusRunning, StartedAt: &started,
	}))
	require.NoError(t, repo.Upsert(ctx, &types.KnowledgeProcessingSpan{
		KnowledgeID: "kid", Attempt: 1, SpanID: "summary", ParentSpanID: "root",
		Name: "postprocess.summary", Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning,
		Metadata:  types.JSONMap{"ordinary_manual_revision": map[string]any{"version": 4}},
		StartedAt: &started,
	}))
	const workers = 2
	var wg sync.WaitGroup
	results := make([]int64, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = repo.CancelOpenSpanByID(ctx, "kid", 1, "summary",
				"INPUT_SNAPSHOT_CHANGED", "superseded", "detail", time.Now(), 2000)
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.EqualValues(t, 1, results[0]+results[1], "exactly one CAS may win")
	stored, err := repo.GetSpan(ctx, "kid", 1, "summary")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, types.SpanStatusCancelled, stored.Status)
	assert.Equal(t, stored.Metadata, types.JSONMap{"ordinary_manual_revision": map[string]any{"version": float64(4)}})
	require.NotNil(t, stored.StartedAt)
	assert.True(t, stored.StartedAt.Equal(started))
}
