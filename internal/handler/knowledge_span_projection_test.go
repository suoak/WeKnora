package handler

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A historical root closure marks an unused attempt skipped while the current
// knowledge row is completed. Missing stages in that attempt must stay skipped
// rather than being synthesized as successful from the current parse_status.
func TestBuildSpanTree_SkippedHistoricalRootRendersSkippedPlaceholders(t *testing.T) {
	now := time.Now()
	rows := []types.KnowledgeProcessingSpan{{
		KnowledgeID: "kid", Attempt: 1, SpanID: "root-old",
		Name: "knowledge_processing", Kind: types.SpanKindRoot,
		Status: types.SpanStatusSkipped, StartedAt: &now, FinishedAt: &now,
	}}

	tree, currentStage, lastFail := buildSpanTree("kid", 1, rows, types.ParseStatusCompleted)

	require.NotNil(t, tree)
	assert.Equal(t, types.SpanStatusSkipped, tree.Status)
	assert.Empty(t, currentStage)
	assert.Nil(t, lastFail)
	require.Len(t, tree.Children, len(types.AllStages))
	for _, child := range tree.Children {
		assert.Equal(t, types.SpanKindStage, child.Kind)
		assert.Equal(t, types.SpanStatusSkipped, child.Status,
			"missing stage %s must not be fabricated as done from current parse_status", child.Name)
		assert.Nil(t, child.StartedAt, "placeholder %s must not fabricate a start time", child.Name)
		assert.Nil(t, child.FinishedAt, "placeholder %s must not fabricate a finish time", child.Name)
		assert.Zero(t, child.DurationMs, "placeholder %s must not fabricate a duration", child.Name)
	}
}

// Real stage/subspan rows in the skipped attempt are preserved unchanged.
func TestBuildSpanTree_SkippedHistoricalRootPreservesActualRows(t *testing.T) {
	started := time.Now().Add(-2 * time.Second)
	finished := started.Add(time.Second)
	rows := []types.KnowledgeProcessingSpan{
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "root-old",
			Name: "knowledge_processing", Kind: types.SpanKindRoot,
			Status: types.SpanStatusSkipped, StartedAt: &started, FinishedAt: &finished,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "chunk", ParentSpanID: "root-old",
			Name: types.StageChunking, Kind: types.SpanKindStage,
			Status: types.SpanStatusDone, StartedAt: &started, FinishedAt: &finished, DurationMs: 1000,
		},
		{
			KnowledgeID: "kid", Attempt: 1, SpanID: "summary", ParentSpanID: "chunk",
			Name: "postprocess.summary", Kind: types.SpanKindSubSpan,
			Status: types.SpanStatusCancelled, ErrorCode: "INPUT_SNAPSHOT_CHANGED",
			StartedAt: &started, FinishedAt: &finished, DurationMs: 500,
		},
	}

	tree, _, _ := buildSpanTree("kid", 1, rows, types.ParseStatusCompleted)
	require.NotNil(t, tree)
	assert.Equal(t, types.SpanStatusSkipped, tree.Status)
	statuses := stageStatuses(t, tree)
	assert.Equal(t, types.SpanStatusDone, statuses[types.StageChunking])
	for _, name := range types.AllStages {
		if name == types.StageChunking {
			continue
		}
		assert.Equal(t, types.SpanStatusSkipped, statuses[name])
	}
	var chunk, summary *types.SpanTreeNode
	for _, child := range tree.Children {
		if child.SpanID == "chunk" {
			chunk = child
		}
	}
	require.NotNil(t, chunk)
	assert.Equal(t, int64(1000), chunk.DurationMs)
	for _, child := range chunk.Children {
		if child.SpanID == "summary" {
			summary = child
		}
	}
	require.NotNil(t, summary, "real subspan rows must stay attached and unchanged")
	assert.Equal(t, types.SpanStatusCancelled, summary.Status)
	assert.Equal(t, "INPUT_SNAPSHOT_CHANGED", summary.ErrorCode)
	assert.Equal(t, int64(500), summary.DurationMs)
}

// The ordinary completed attempt with missing stage rows keeps its existing
// done placeholders; a non-skipped root is unchanged by the skipped-root rule.
func TestBuildSpanTree_CurrentCompletedAttemptStillSynthesizesDone(t *testing.T) {
	now := time.Now()
	finished := now.Add(time.Second)
	rows := []types.KnowledgeProcessingSpan{
		{
			KnowledgeID: "kid", Attempt: 2, SpanID: "root-current",
			Name: "knowledge_processing", Kind: types.SpanKindRoot,
			Status: types.SpanStatusDone, StartedAt: &now, FinishedAt: &finished,
		},
		{
			KnowledgeID: "kid", Attempt: 2, SpanID: "doc", ParentSpanID: "root-current",
			Name: types.StageDocReader, Kind: types.SpanKindStage,
			Status: types.SpanStatusDone, StartedAt: &now, FinishedAt: &finished, DurationMs: 1000,
		},
	}

	tree, _, _ := buildSpanTree("kid", 2, rows, types.ParseStatusCompleted)
	require.NotNil(t, tree)
	assert.Equal(t, types.SpanStatusDone, tree.Status)
	statuses := stageStatuses(t, tree)
	for _, name := range types.AllStages {
		assert.Equal(t, types.SpanStatusDone, statuses[name])
	}
	for _, child := range tree.Children {
		if child.Name == types.StageDocReader {
			assert.Equal(t, int64(1000), child.DurationMs)
		}
	}
}
