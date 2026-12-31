package session

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pendingSourceRevocation struct {
	access.WebUserLookup
	denials atomic.Int64
}

func (r *pendingSourceRevocation) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	user, err := r.WebUserLookup.GetUserByID(ctx, id)
	if err != nil || user == nil || !user.IsActive {
		return user, err
	}
	// Return the current identity as revoked without mutating the original grant.
	revoked := *user
	revoked.IsActive = false
	r.denials.Add(1)
	return &revoked, nil
}

func TestPendingInputUnpreparedRefreshDenialCanStopAndReadmit(t *testing.T) {
	h, root, previous, _, store, queue, session := pendingLifecycleFixture(t, "pre_prepare_refresh_denial")
	// Start from a fresh source stream. Produce the trusted pending failure through
	// the real scoped producer before revoking the next scope lookup.
	async, cancel := context.WithCancel(root)
	defer cancel()
	source := &sseStreamContext{assistantMessage: previous.assistantMessage, asyncCtx: async, cancel: cancel}
	source.assistantMessage.IsCompleted = false
	source.assistantMessage.ExecutionContext.ExecutionTerminal = nil
	store.row.IsCompleted = false
	store.row.ExecutionContext.ExecutionTerminal = nil
	producer := &scopedProofStreamManager{StreamManager: queue, handler: h, stream: source, tenant: 1}
	require.ErrorIs(t, producer.failLocked(root, "s", "m", store, answerwindow.ErrPendingInput), access.ErrForbidden)
	require.True(t, source.proofSealed)
	require.True(t, source.pendingInputFailure.Load())
	require.False(t, source.pendingInputDenied.Load())
	require.ErrorIs(t, async.Err(), context.Canceled)
	require.Equal(t, steerExitFollowUp, h.steerExitMode(root, previous, source))

	revocation := &pendingSourceRevocation{WebUserLookup: h.webWorkspaceAccess.Users}
	h.webWorkspaceAccess.Users = revocation
	follow := h.finishAgentQATurn(root, previous, source)
	if follow != nil {
		defer follow.pendingHandoffCancel()
	}
	require.Nil(t, follow)
	require.EqualValues(t, 1, revocation.denials.Load(), "the first fresh scope lookup actually observed revocation")
	require.Zero(t, queue.claims.Load(), "the refresh failed before Prepare")
	require.Zero(t, store.pairCalls.Load())
	require.Zero(t, queue.starts.Load())
	require.Zero(t, session.calls.Load())
	sealed, err := store.GetMessage(root, "s", "m")
	require.NoError(t, err)
	require.True(t, sealed.IsCompleted)
	require.NotNil(t, sealed.ExecutionContext.ExecutionTerminal)
	require.Equal(t, "r", sealed.ExecutionContext.ExecutionTerminal.RequestID)
	rows, err := queue.ReadSteerEventsStrict(root, "s", "m")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, []string{"first", "second"}, []string{rows[0].ID, rows[1].ID})
	require.False(t, steerEventConsumed(rows[0]))
	require.False(t, steerEventConsumed(rows[1]))
	next := &qaRequestContext{sessionID: "s"}
	require.Error(t, h.rejectIfOtherAgentRunLive(root, next), "retained input still needs the owner's Stop")

	response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	state, err := queue.LookupPendingInput(root, "s")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, "stopped", state.Phase)
	require.Equal(t, "m", state.Key.SourceMessage)
	require.Equal(t, "r", state.Key.SourceRun)
	require.Empty(t, state.Key.EventID)
	ready, err := queue.PendingInputStopReady(root, state.Key, state.Token)
	require.NoError(t, err)
	live, run, err := queue.GetLiveRun(root, "s")
	require.NoError(t, err)
	assert.True(t, ready, "the HTTP confirmation and the prior owning exit must converge")
	assert.Empty(t, live)
	assert.Empty(t, run)
	assert.NoError(t, h.rejectIfOtherAgentRunLive(root, next))
	require.EqualValues(t, 1, revocation.denials.Load())
	require.Zero(t, queue.starts.Load())
	require.Zero(t, session.calls.Load())
}

const pendingSourceReadOutage = "injected retained-source exit read failure"

type pendingRetainedSourceRedis struct {
	*stream.RedisStreamManager
	server *miniredis.Miniredis
	armed  atomic.Bool
	mu     sync.Mutex
	hits   int
	err    error
}

func (r *pendingRetainedSourceRedis) GetEvents(ctx context.Context, session, message string,
	offset int,
) ([]interfaces.StreamEvent, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The watcher reads with its own timeout. Only the owning QA teardown
	// reads this source without that deadline after AgentComplete arms the fault.
	if _, watched := ctx.Deadline(); watched || session != "s" || message != "m" || offset != 0 ||
		!r.armed.CompareAndSwap(true, false) {
		return r.RedisStreamManager.GetEvents(ctx, session, message, offset)
	}
	r.server.SetError("ERR " + pendingSourceReadOutage)
	defer r.server.SetError("")
	rows, next, err := r.RedisStreamManager.GetEvents(ctx, session, message, offset)
	r.hits++
	r.err = err
	return rows, next, err
}

const pendingRetainedSourceAnswer = "successfully completed ordinary answer"

type pendingRetainedSourceQA struct {
	*pendingLifecycleSession
	queue *pendingRetainedSourceRedis
}

func (s *pendingRetainedSourceQA) AgentQA(ctx context.Context, qa *types.QARequest, bus *event.EventBus) error {
	if s.calls.Add(1) != 1 || qa.KnowledgeScope != nil || qa.AssistantMessageID != "m" {
		return errors.New("unexpected retained-source QA invocation")
	}
	if err := s.queue.AppendSteerEvents(ctx, "s", qa.AssistantMessageID, []interfaces.StreamEvent{
		steerEventWithDelivery("next", "queued while the source is live", steerDeliveryAfter),
	}); err != nil {
		return err
	}
	if err := bus.Emit(ctx, event.Event{
		Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: pendingRetainedSourceAnswer, Done: true},
	}); err != nil {
		return err
	}
	if err := bus.Emit(ctx, event.Event{
		Type: event.EventAgentComplete,
		Data: event.AgentCompleteData{MessageID: qa.AssistantMessageID, FinalAnswer: pendingRetainedSourceAnswer},
	}); err != nil {
		return err
	}
	s.queue.armed.Store(true)
	return nil
}

func TestPendingInputStopAfterSuccessfulSourceRetainsHistoryOnRedisReadFailure(t *testing.T) {
	server := miniredis.RunT(t)
	redis, err := stream.NewRedisStreamManager(server.Addr(), "", "", 0, "pending-retained-http", time.Hour)
	require.NoError(t, err)
	t.Cleanup(func() { _ = redis.Close() })
	h, _, previous, _, store, _, session := pendingLifecycleFixture(t, "retained_successful_source")
	root := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	const configHash = "ordinary-source-config"
	for _, row := range []*types.Message{previous.assistantMessage, store.row} {
		row.IsCompleted = false
		row.ExecutionContext = types.MessageExecutionContext{AgentConfigHash: configHash}
	}
	// The source already owns its original pair. executeQA still publishes the
	// live marker, runs the real event handlers and waits for the owning defer.
	previous.ctx, previous.skipSSE = root, true
	previous.query, previous.userInput, previous.userMessageID = "ordinary question", "ordinary question", "source-user"
	previous.knowledgeScope = nil
	queue := &pendingRetainedSourceRedis{RedisStreamManager: redis, server: server}
	qa := &pendingRetainedSourceQA{pendingLifecycleSession: session, queue: queue}
	h.streamManager, h.sessionService = queue, qa
	h.executeQA(previous, qaModeAgent, false)
	require.NotNil(t, previous.streamCtx)
	require.EqualValues(t, 1, session.calls.Load())
	queue.mu.Lock()
	hits, readErr := queue.hits, queue.err
	queue.mu.Unlock()
	require.Equal(t, 1, hits, "the owning exit check actually performed the faulted Redis read")
	require.ErrorContains(t, readErr, pendingSourceReadOutage)
	waitForPendingExitSignal(t, previous.streamCtx.stopWatcherDone, "watcher to see the successful completion")

	before, err := store.GetMessage(root, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 1, store.messageUpdates, "the ordinary completion reached persistence")
	require.True(t, before.IsCompleted)
	require.Equal(t, pendingRetainedSourceAnswer, before.Content)
	require.Nil(t, before.ExecutionContext.KnowledgeScope)
	require.Nil(t, before.ExecutionContext.ExecutionTerminal)
	require.Equal(t, configHash, before.ExecutionContext.AgentConfigHash)
	frames, _, err := redis.GetEvents(root, "s", "m", 0)
	require.NoError(t, err, "Redis recovered before the owner's Stop")
	require.Contains(t, pendingExitFrameTypes(frames), types.ResponseTypeComplete)
	require.NotContains(t, pendingExitFrameTypes(frames), types.ResponseType(event.EventStop))
	rows, err := redis.ReadSteerEventsStrict(root, "s", "m")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "next", rows[0].ID)
	require.False(t, steerEventConsumed(rows[0]))

	response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	after, err := store.GetMessage(root, "s", "m")
	require.NoError(t, err)
	readBack, _, err := redis.GetEvents(root, "s", "m", 0)
	require.NoError(t, err)
	assert.Equal(t, before, after, "late Stop must preserve the persisted successful source")
	assert.Equal(t, frames, readBack, "late Stop must not add a frame to the successful source")
	assert.Zero(t, store.finalizeCalls)
	assert.Zero(t, store.pairCalls.Load())
	assert.EqualValues(t, 1, session.calls.Load(), "the queued task was not replayed")
	queue.mu.Lock()
	hits = queue.hits
	queue.mu.Unlock()
	assert.Equal(t, 1, hits, "the failure was confined to the owning exit read")
}
