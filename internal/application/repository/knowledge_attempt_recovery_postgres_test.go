package repository

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAttemptRecoveryPostgresAdmission(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, status := range []string{
		"future", types.SpanStatusFailed, types.SpanStatusRunning, types.SpanStatusPending,
		types.SpanStatusSkipped,
	} {
		t.Run(status, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			child := types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 1, Kind: types.SpanKindStage, SpanID: uuid.NewString(),
				Name: "child", Status: status,
			}
			var root types.KnowledgeProcessingSpan
			require.NoError(t, db.Where("knowledge_id=?", k.ID).Take(&root).Error)
			require.Equal(t, types.SpanStatusDone, root.Status)
			child.ParentSpanID = root.SpanID
			require.NoError(t, db.Create(&child).Error)
			_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
			spans := &knowledgeSpanRepository{db: db}
			request := &types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, SpanID: uuid.NewString(), Kind: types.SpanKindRoot,
				Status: types.SpanStatusRunning, Name: "knowledge_processing",
			}
			if status == types.SpanStatusSkipped {
				require.NoError(t, err)
				_, err = spans.CreateOrdinaryRootAttempt(ctx, request)
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				return
			}
			require.ErrorIs(t, err, types.ErrReparseCleanupReview)
			var count int64
			require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
				Where("knowledge_id=?", k.ID).Count(&count).Error)
			require.Zero(t, count)
			if status == types.SpanStatusRunning || status == types.SpanStatusFailed {
				next, err := spans.CreateOrdinaryRootAttempt(ctx, request)
				require.NoError(t, err)
				require.Equal(t, 2, next)
			}
		})
	}
}

func TestAttemptRecoveryPostgresOwnership(t *testing.T) {
	db := reparseCleanupPG(t)
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX recovery_span ON knowledge_processing_spans(knowledge_id,"+
		" attempt, span_id)").Error)
	r, k, ctx := newReparseRaceFixture(t, db)
	spans := &knowledgeSpanRepository{db: db}
	request := &types.KnowledgeProcessingSpan{
		KnowledgeID: k.ID, SpanID: uuid.NewString(), Kind: types.SpanKindRoot,
		Status: types.SpanStatusRunning, Name: "knowledge_processing",
	}
	n, err := spans.CreateOrdinaryRootAttempt(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	request.ID = 0
	request.Status = types.SpanStatusDone
	require.NoError(t, spans.Upsert(ctx, request))
	run, err := r.PrepareReparseCleanup(ctx, k, n, strings.Repeat("b", 64))
	require.NoError(t, err)
	// Even replay of an existing SpanID must not bypass a later ownership denial.
	_, err = spans.CreateOrdinaryRootAttempt(ctx, request)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
	// Isolate the consumer write guard with a synthetic received receipt.
	require.NoError(t, db.Model(run).Updates(map[string]any{
		"state": "accounted", "dispatch_state": "received", "target_attempt": n + 1, "lifecycle_version": 7,
	}).Error)
	current := types.WithAssetTaskFence(ctx, k.ID, 7)
	old := types.WithAssetTaskFence(ctx, k.ID, 6)
	row := &types.KnowledgeProcessingSpan{
		KnowledgeID: k.ID, Attempt: n + 1, SpanID: uuid.NewString(), Kind: types.SpanKindStage,
		Status: types.SpanStatusRunning, Name: "child",
	}
	require.ErrorIs(t, spans.Upsert(old, row), types.ErrReparseCleanupReview)
	require.ErrorIs(t, spans.Upsert(current, request), types.ErrReparseCleanupReview)
	require.NoError(t, spans.Upsert(current, row))
	row.Status = types.SpanStatusDone
	require.ErrorIs(t, spans.Upsert(old, row), types.ErrReparseCleanupReview)
	saved, err := spans.GetSpan(ctx, k.ID, n+1, row.SpanID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, types.SpanStatusRunning, saved.Status)
	_, err = spans.CreateOrdinaryRootAttempt(current, request)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
}
