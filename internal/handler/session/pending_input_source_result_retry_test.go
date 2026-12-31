package session

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type pendingSourceResultReadFault struct {
	*pendingLifecycleMessages
	failing atomic.Bool
	hits    atomic.Int64
}

func (m *pendingSourceResultReadFault) GetMessageStreamAuth(ctx context.Context,
	session, message string,
) (*types.Message, error) {
	if m.failing.Load() {
		m.hits.Add(1)
		return nil, errors.New("fixture source result read unavailable")
	}
	return m.pendingLifecycleMessages.GetMessageStreamAuth(ctx, session, message)
}

func TestPendingInputUnknownStoredResultRequiresBoundReadBeforeStop(t *testing.T) {
	h, root, _, _, store, queue, session := pendingLifecycleFixture(t, "source_result_retry")
	store.row.ExecutionContext.KnowledgeScope = nil
	store.row.ExecutionContext.ExecutionTerminal = nil
	store.row.IsCompleted, store.row.Content = true, "already stored successful source"
	key := interfaces.PendingInputKey{
		TenantID: 1, OwnerID: "user-a", SessionID: "s", SourceMessage: "m", SourceRun: "r",
	}
	// An exit is trustworthy even when the earlier result read was unknown.
	// It must not by itself claim a successful stored outcome or release Stop.
	require.NoError(t, queue.RetainPendingInputSourceExit(root, key))
	completed, err := queue.PendingInputSourceCompleted(root, key, "")
	require.NoError(t, err)
	require.False(t, completed)
	fault := &pendingSourceResultReadFault{pendingLifecycleMessages: store}
	fault.failing.Store(true)
	h.messageService = fault
	before, err := store.GetMessage(root, "s", "m")
	require.NoError(t, err)
	framesBefore, _, err := queue.GetEvents(root, "s", "m", 0)
	require.NoError(t, err)
	response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.EqualValues(t, 1, fault.hits.Load())
	framesAfter, _, err := queue.GetEvents(root, "s", "m", 0)
	require.NoError(t, err)
	require.Equal(t, framesBefore, framesAfter, "unknown storage must fail before appending a Stop frame")
	require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
	fault.failing.Store(false)
	response = pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	after, err := store.GetMessage(root, "s", "m")
	require.NoError(t, err)
	require.Equal(t, before, after)
	framesAfter, _, err = queue.GetEvents(root, "s", "m", 0)
	require.NoError(t, err)
	require.Equal(t, framesBefore, framesAfter)
	state, err := queue.LookupPendingInput(root, "s")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, key, state.Key)
	ready, err := queue.PendingInputStopReady(root, key, "")
	require.NoError(t, err)
	require.True(t, ready)
	require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
	require.Zero(t, store.finalizeCalls)
	require.Zero(t, session.calls.Load())
}
