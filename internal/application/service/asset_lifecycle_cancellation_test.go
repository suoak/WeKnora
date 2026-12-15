package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// Queue access panics through the nil interface: verification must use SQL only.
type assetCancellationInspector struct{ interfaces.TaskInspector }

func TestAssetCancellationConfirmsFenceWithoutQueueIO(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	pool, err := s.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	s.inspector = &assetCancellationInspector{}
	_, err = s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "fence-no-redis"})
	require.NoError(t, err)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.Equal(t, "task_fence_confirmed", op.Op)
	before := string(op.Payload)
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, nil, nil))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, before, string(op.Payload))
	require.Zero(t, op.FailCount)
}

func TestAssetCancellationFailureMetadataSurvivesDisconnect(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "fence-failure-metadata"})
	require.NoError(t, err)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	request, disconnect := context.WithCancel(ctx)
	disconnect()
	require.NoError(t, recordAssetTaskFenceFailure(request, s.db, op.ID))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Zero(t, op.FailCount, "a late failure cannot rewrite completed evidence")
	require.NoError(t, s.db.Model(&op).Updates(map[string]any{"op": "verify_task_fence", "claimed_at": nil}).Error)
	before := string(op.Payload)
	require.NoError(t, recordAssetTaskFenceFailure(request, s.db, op.ID))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, 1, op.FailCount)
	require.NotNil(t, op.ClaimedAt)
	require.Equal(t, before, string(op.Payload))
}

func TestAssetCancellationOldIntentCannotCancelRestoredGeneration(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	oldScope := types.WithLegacyReadScope(ctx)
	require.NoError(t, types.CheckAssetDocumentRead(s.db.WithContext(oldScope), document.ID, document.KnowledgeBaseID))
	results, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "fence-before-restore"})
	require.NoError(t, err)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	before := string(op.Payload)
	restored, err := s.Restore(ctx, AssetRestoreRequest{
		RecordIDs: []string{results[0].RecordID}, OperationID: "restore-before-fence-retry",
	})
	require.NoError(t, err)
	require.Len(t, restored, 1)
	require.NoError(t, s.db.Model(&op).Updates(map[string]any{"op": "cancel_tasks", "claimed_at": nil}).Error)
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, &assetCancellationInspector{}, nil))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, "tasks_superseded", op.Op)
	require.Equal(t, before, string(op.Payload))
	guard := repository.NewKnowledgeRepository(s.db).(interface {
		AssetTaskContext(context.Context, uint64, string, string, int64) (context.Context, bool, error)
	})
	_, installed, err := guard.AssetTaskContext(ctx, op.TenantID, document.ID, "", results[0].Version-1)
	require.True(t, installed)
	require.ErrorIs(t, err, types.ErrAssetTaskSuperseded)
	require.ErrorIs(t, types.CheckLegacyReadScope(s.db.WithContext(oldScope)), types.ErrAssetTaskSuperseded,
		"the actual pre-trash response scope must remain invalid after restore")
	require.ErrorIs(t, types.CheckAssetDocumentRead(s.db.WithContext(oldScope), document.ID, document.KnowledgeBaseID),
		types.ErrAssetTaskSuperseded)
	_, installed, err = guard.AssetTaskContext(context.Background(), op.TenantID, document.ID, "", restored[0].Version)
	require.True(t, installed)
	require.NoError(t, err)
}

func TestAssetCancellationRejectsMismatchedDurableIntent(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "fence-mismatch"})
	require.NoError(t, err)
	require.NoError(t, s.db.Model(&types.TaskPendingOp{}).Where("scope_id=?", document.ID).
		Updates(map[string]any{
			"op": "verify_task_fence", "claimed_at": nil,
			"payload": []byte(`{"knowledge_id":"other","version":1,"state":"trashed"}`),
		}).Error)
	require.ErrorIs(t, drainAssetTaskCancellations(ctx, s.db, nil, nil), ErrInvalidAssetRequest)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.Equal(t, "verify_task_fence", op.Op)
	require.Equal(t, 1, op.FailCount)
}

func TestAssetCancellationCanceledRequestRetainsPendingIntent(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "fence-disconnect"})
	require.NoError(t, err)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.NoError(t, s.db.Model(&op).Updates(map[string]any{"op": "verify_task_fence", "claimed_at": nil}).Error)
	request, disconnect := context.WithCancel(ctx)
	disconnect()
	require.ErrorIs(t, confirmAssetTaskCancellation(request, s.db, nil, op.ID), context.Canceled)
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, "verify_task_fence", op.Op)
	require.NoError(t, drainAssetTaskCancellations(ctx, s.db, nil, nil))
}
