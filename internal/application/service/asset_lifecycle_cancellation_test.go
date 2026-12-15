package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type assetCancellationInspector struct {
	interfaces.TaskInspector
	calls  atomic.Int32
	queued atomic.Bool
	cancel func(context.Context, string) error
}

func (i *assetCancellationInspector) CancelTasksForKnowledge(ctx context.Context, id string) (int, int, error) {
	i.calls.Add(1)
	if i.cancel != nil {
		return 0, 0, i.cancel(ctx, id)
	}
	return 0, 0, nil
}

func (i *assetCancellationInspector) HasQueuedTasksForKnowledge(context.Context, string) (bool, error) {
	return i.queued.Load(), nil
}

func TestAssetCancellationRetriesAfterWorkerRestartWithoutClearingEvidence(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	i := &assetCancellationInspector{cancel: func(context.Context, string) error {
		return errors.New("synthetic inspector outage")
	}}
	s.inspector = i
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "cancel-restart"})
	require.NoError(t, err, "committed retention does not fail because cancellation must retry")
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope=? AND scope_id=?", "knowledge_asset", document.ID).Take(&op).Error)
	require.Equal(t, "cancel_tasks", op.Op)
	require.Equal(t, 1, op.FailCount)
	require.EqualValues(t, 1, i.calls.Load())
	before := string(op.Payload)
	// A subsequent worker uses only the durable intent, not the HTTP context.
	i = &assetCancellationInspector{}
	require.NoError(t, s.db.Model(&op).Update("claimed_at", time.Now().Add(-2*time.Minute)).Error)
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, i, nil))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, "tasks_cancelled", op.Op)
	require.Equal(t, before, string(op.Payload))
	require.Equal(t, 1, op.FailCount, "retry evidence remains available")
	require.EqualValues(t, 1, i.calls.Load())
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, i, nil))
	require.EqualValues(t, 1, i.calls.Load(), "completed intents are idempotent")
}

func TestAssetCancellationConfirmsQueueAbsenceInsteadOfBestEffortCounts(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	i := &assetCancellationInspector{}
	i.queued.Store(true)
	s.inspector = i
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "cancel-remaining"})
	require.NoError(t, err)
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.Equal(t, "cancel_tasks", op.Op)
	require.Equal(t, 1, op.FailCount)
	require.NoError(t, s.db.Model(&op).Update("claimed_at", time.Now().Add(-2*time.Minute)).Error)
	i.queued.Store(false)
	require.NoError(t, drainAssetTaskCancellations(ctx, s.db, i, nil))
	require.NoError(t, s.db.First(&op, op.ID).Error)
	require.Equal(t, "tasks_cancelled", op.Op)
}

func TestAssetCancellationOldIntentCannotCancelRestoredGeneration(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	results, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "cancel-before-restore"})
	require.NoError(t, err)
	_, err = s.Restore(ctx, AssetRestoreRequest{
		RecordIDs: []string{results[0].RecordID}, OperationID: "restore-before-cancel",
	})
	require.NoError(t, err)
	i := &assetCancellationInspector{}
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, i, nil))
	require.Zero(t, i.calls.Load(), "a delayed old intent cannot cancel new-generation work")
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.Equal(t, "tasks_superseded", op.Op)
	require.NotEmpty(t, op.Payload)
}

func TestAssetCancellationRejectsMismatchedDurableIntent(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "cancel-mismatch"})
	require.NoError(t, err)
	require.NoError(t, s.db.Model(&types.TaskPendingOp{}).Where("scope_id=?", document.ID).
		Update("payload", []byte(`{"knowledge_id":"other","version":1,"state":"trashed"}`)).Error)
	i := &assetCancellationInspector{}
	require.ErrorIs(t, drainAssetTaskCancellations(ctx, s.db, i, nil), ErrInvalidAssetRequest)
	require.Zero(t, i.calls.Load())
	var op types.TaskPendingOp
	require.NoError(t, s.db.Where("scope_id=?", document.ID).Take(&op).Error)
	require.Equal(t, "cancel_tasks", op.Op)
	require.Equal(t, 1, op.FailCount)
}

func TestAssetCancellationRequestDisconnectDoesNotReleaseRestoreFence(t *testing.T) {
	s, ctx, _, _, document := assetBusinessFixture(t)
	results, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{document.ID}, OperationID: "cancel-disconnect"})
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()
	i := &assetCancellationInspector{cancel: func(context.Context, string) error {
		close(entered)
		<-release // Model the actual best-effort inspector that ignores context.
		return nil
	}}
	request, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	finished := make(chan error, 1)
	go func() { finished <- drainAssetTaskCancellations(request, s.db, i, nil) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not start")
	}
	disconnect()
	restored := make(chan error, 1)
	go func() {
		_, err := s.Restore(ctx, AssetRestoreRequest{
			RecordIDs: []string{results[0].RecordID}, OperationID: "restore-during-cancellation",
		})
		restored <- err
	}()
	select {
	case err := <-restored:
		t.Fatalf("restore crossed an in-flight cancellation fence: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not finish after release")
	}
	select {
	case err := <-restored:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not finish after cancellation")
	}
	require.EqualValues(t, 1, i.calls.Load())
	require.NoError(t, drainAssetTaskCancellations(context.Background(), s.db, i, nil))
	require.EqualValues(t, 1, i.calls.Load())
}
