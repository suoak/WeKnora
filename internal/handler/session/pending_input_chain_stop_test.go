package session

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pendingChainFirstQuery  = "first unscoped turn"
	pendingChainSecondQuery = "second unscoped turn"
	pendingChainAnswer      = "completed answer from the first successor"
)

type pendingChainInvocation struct {
	ctx context.Context
	qa  *types.QARequest
}

type pendingChainQA struct {
	*pendingLifecycleSession
	successfulQuery string
	enteredWait     chan pendingChainInvocation
	canceled        chan struct{}
	allowExit       chan struct{}
	returned        chan struct{}
	abort           chan struct{}
	waiting         atomic.Bool
}

func newPendingChainQA(session *pendingLifecycleSession, successfulQuery string) *pendingChainQA {
	return &pendingChainQA{
		pendingLifecycleSession: session, successfulQuery: successfulQuery,
		enteredWait: make(chan pendingChainInvocation, 1), canceled: make(chan struct{}),
		allowExit: make(chan struct{}), returned: make(chan struct{}), abort: make(chan struct{}),
	}
}

func (s *pendingChainQA) AgentQA(ctx context.Context, qa *types.QARequest, bus *event.EventBus) error {
	s.calls.Add(1)
	if s.successfulQuery != "" && qa.Query == s.successfulQuery {
		if err := bus.Emit(ctx, event.Event{
			Type: event.EventAgentFinalAnswer,
			Data: event.AgentFinalAnswerData{Content: pendingChainAnswer, Done: true},
		}); err != nil {
			return err
		}
		return bus.Emit(ctx, event.Event{
			Type: event.EventAgentComplete,
			Data: event.AgentCompleteData{MessageID: qa.AssistantMessageID, FinalAnswer: pendingChainAnswer},
		})
	}
	// Only the first waiting invocation owns the exit signals. Any unexpected
	// replay remains counted without blocking on a shared channel.
	if !s.waiting.CompareAndSwap(false, true) {
		return context.Canceled
	}
	s.enteredWait <- pendingChainInvocation{ctx: ctx, qa: qa}
	defer close(s.returned)
	select {
	case <-ctx.Done():
		close(s.canceled)
	case <-s.abort:
		return context.Canceled
	}
	select {
	case <-s.allowExit:
		return ctx.Err()
	case <-s.abort:
		return context.Canceled
	}
}

func (s *pendingChainQA) waitForEntry(t *testing.T) pendingChainInvocation {
	t.Helper()
	select {
	case entry := <-s.enteredWait:
		require.NoError(t, entry.ctx.Err())
		require.Nil(t, entry.qa.KnowledgeScope)
		return entry
	case <-time.After(5 * time.Second):
		t.Fatal("unscoped successor never entered AgentQA")
		return pendingChainInvocation{}
	}
}

func seedPendingChain(t *testing.T, ctx context.Context, previous *qaRequestContext, source *sseStreamContext,
	store *pendingLifecycleMessages, queue *pendingLifecycleQueue, agentConfigHash string,
	rows ...interfaces.StreamEvent,
) {
	t.Helper()
	previous.knowledgeScope = nil
	for _, row := range []*types.Message{source.assistantMessage, store.row} {
		row.ExecutionContext.KnowledgeScope = nil
		row.ExecutionContext.AgentConfigHash = agentConfigHash
	}
	for _, id := range []string{"first", "second"} {
		_, err := queue.DeleteSteerEvent(ctx, "s", "m", id)
		require.NoError(t, err)
	}
	require.NoError(t, queue.AppendSteerEvents(ctx, "s", "m", rows))
}

func TestPendingInputChainedNilScopeStopPreservesSuccessfulSource(t *testing.T) {
	for _, side := range []string{"source", "target"} {
		t.Run(side, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, previous, source, store, queue, session := pendingLifecycleFixture(t, "chain_stop")
				seedPendingChain(t, root, previous, source, store, queue, "",
					steerEventWithDelivery("first", pendingChainFirstQuery, steerDeliveryInject),
					steerEventWithDelivery("second", pendingChainSecondQuery, steerDeliveryAfter))
				first := h.finishAgentQATurn(root, previous, source)
				require.NotNil(t, first)
				defer first.pendingHandoffCancel()
				require.Nil(t, first.knowledgeScope)
				qa := newPendingChainQA(session, pendingChainFirstQuery)
				defer close(qa.abort)
				h.sessionService = qa
				h.startSteerFollowUp(root, first)
				second := qa.waitForEntry(t)
				require.Equal(t, pendingChainSecondQuery, second.qa.Query)
				waitForPendingExitSignal(t, first.ctx.Done(), "successful first successor to exit")

				firstID, secondID := first.assistantMessage.ID, second.qa.AssistantMessageID
				state, err := queue.LookupPendingInput(root, "s")
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Equal(t, "issued", state.Phase)
				require.True(t, state.Issued)
				require.Equal(t, firstID, state.Key.SourceMessage)
				require.Equal(t, first.requestID, state.Key.SourceRun)
				require.Equal(t, "second", state.Key.EventID)
				_, target, targetRun := state.Key.IDs()
				require.Equal(t, secondID, target)
				live, run, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, secondID, live)
				require.Equal(t, targetRun, run)
				require.EqualValues(t, 2, qa.calls.Load())
				before, err := store.GetMessage(root, "s", firstID)
				require.NoError(t, err)
				require.True(t, before.IsCompleted)
				require.Equal(t, pendingChainAnswer, before.Content)
				require.Nil(t, before.ExecutionContext.KnowledgeScope)
				require.Nil(t, before.ExecutionContext.ExecutionTerminal)
				firstFrames, _, err := queue.GetEvents(root, "s", firstID, 0)
				require.NoError(t, err)
				require.Condition(t, func() bool {
					for _, frame := range firstFrames {
						if frame.Type == types.ResponseTypeComplete && frame.Done {
							return true
						}
					}
					return false
				}, "the first successor must have published a completed answer before Stop")
				require.NotContains(t, pendingExitFrameTypes(firstFrames), types.ResponseType(event.EventStop))

				stopID := firstID
				if side == "target" {
					stopID = secondID
				}
				response := pendingLifecycleHTTP(root, t, h, http.MethodPost,
					"/sessions/s/stop", `{"message_id":"`+stopID+`"}`)
				require.Equal(t, http.StatusOK, response.Code)
				waitForPendingExitSignal(t, qa.canceled, "second successor to observe the HTTP stop")
				require.ErrorIs(t, second.ctx.Err(), context.Canceled)
				secondFrames, _, err := queue.GetEvents(root, "s", secondID, 0)
				require.NoError(t, err)
				require.Contains(t, pendingExitFrameTypes(secondFrames), types.ResponseType(event.EventStop))
				exited, err := queue.PendingInputExitRecorded(root, state.Key, state.Token)
				require.NoError(t, err)
				require.False(t, exited, "Stop acknowledges a request while the model call is still held")
				close(qa.allowExit)
				waitForPendingExitSignal(t, qa.returned, "second successor to return from AgentQA")
				synctest.Wait()
				exited, err = queue.PendingInputExitRecorded(root, state.Key, state.Token)
				require.NoError(t, err)
				require.True(t, exited)
				live, run, err = queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Empty(t, live)
				require.Empty(t, run)
				require.EqualValues(t, 2, qa.calls.Load())

				after, err := store.GetMessage(root, "s", firstID)
				require.NoError(t, err)
				readBack, _, err := queue.GetEvents(root, "s", firstID, 0)
				require.NoError(t, err)
				assert.Equal(t, firstFrames, readBack, "the successful source's stream must be unchanged")
				assert.Equal(t, before, after,
					"the successful source's persisted answer and terminal must be unchanged")
			})
		})
	}
}

type pendingChainDelayedUpdate struct {
	*pendingLifecycleMessages
	target      string
	draft       chan types.Message
	allowUpdate <-chan struct{}
	held        atomic.Bool
}

func (m *pendingChainDelayedUpdate) UpdateMessage(ctx context.Context, row *types.Message) error {
	if row.ID != m.target || !m.held.CompareAndSwap(false, true) {
		return m.pendingLifecycleMessages.UpdateMessage(ctx, row)
	}
	// Keep the write's execution snapshot across the barrier, as an ordinary
	// unscoped row update does when its nonzero execution context is persisted.
	draft := *row
	m.draft <- draft
	<-m.allowUpdate
	return m.pendingLifecycleMessages.UpdateMessage(ctx, &draft)
}

func TestPendingInputNilScopeStopWatcherPreservesConfirmedTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const configHash = "inherited-agent-config-hash"
		h, root, previous, source, store, queue, session := pendingLifecycleFixture(t, "late_stop_writer")
		seedPendingChain(t, root, previous, source, store, queue, configHash,
			steerEventWithDelivery("first", pendingChainFirstQuery, steerDeliveryInject))
		follow := h.finishAgentQATurn(root, previous, source)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		require.NotNil(t, follow.pendingLifecycleKey)
		target := follow.assistantMessage.ID
		require.Equal(t, configHash, follow.assistantMessage.ExecutionContext.AgentConfigHash)
		require.Nil(t, follow.assistantMessage.ExecutionContext.ExecutionTerminal)
		allowUpdate := make(chan struct{})
		releaseUpdate := sync.OnceFunc(func() { close(allowUpdate) })
		defer releaseUpdate()
		delayed := &pendingChainDelayedUpdate{
			pendingLifecycleMessages: store, target: target,
			draft: make(chan types.Message, 1), allowUpdate: allowUpdate,
		}
		qa := newPendingChainQA(session, "")
		defer close(qa.abort)
		h.messageService, h.sessionService = delayed, qa
		h.startSteerFollowUp(root, follow)
		waiting := qa.waitForEntry(t)
		require.Equal(t, target, waiting.qa.AssistantMessageID)
		require.Equal(t, pendingChainFirstQuery, waiting.qa.Query)
		require.NotNil(t, follow.streamCtx)
		watcherDone := follow.streamCtx.stopWatcherDone
		require.NotNil(t, watcherDone)
		state, err := queue.LookupPendingInput(root, "s")
		require.NoError(t, err)
		require.NotNil(t, state)
		require.Equal(t, *follow.pendingLifecycleKey, state.Key)
		require.True(t, state.Issued)
		draftRow, err := store.GetMessage(root, "s", target)
		require.NoError(t, err)
		require.False(t, draftRow.IsCompleted)
		require.Nil(t, draftRow.ExecutionContext.ExecutionTerminal)

		response := pendingLifecycleHTTP(root, t, h, http.MethodPost,
			"/sessions/s/stop", `{"message_id":"m"}`)
		require.Equal(t, http.StatusOK, response.Code)
		confirmed, err := store.GetMessage(root, "s", target)
		require.NoError(t, err)
		require.True(t, confirmed.IsCompleted)
		require.Equal(t, configHash, confirmed.ExecutionContext.AgentConfigHash)
		terminal := types.CloneMessageExecutionTerminal(confirmed.ExecutionContext.ExecutionTerminal)
		require.NotNil(t, terminal)
		require.Equal(t, types.MessageExecutionTerminalStateFailed, terminal.State)
		require.Equal(t, "cancelled", terminal.Code)
		require.Equal(t, follow.requestID, terminal.RequestID)
		require.NoError(t, waiting.ctx.Err(), "HTTP confirmed persistence before the watcher observed Stop")
		waitForPendingExitSignal(t, qa.canceled, "the actual stop watcher to cancel AgentQA")
		require.ErrorIs(t, waiting.ctx.Err(), context.Canceled)
		synctest.Wait()
		select {
		case draft := <-delayed.draft:
			require.Equal(t, follow.requestID, draft.RequestID)
			require.Equal(t, configHash, draft.ExecutionContext.AgentConfigHash)
			if draft.ExecutionContext.ExecutionTerminal != nil {
				require.Equal(t, terminal, draft.ExecutionContext.ExecutionTerminal)
			}
		default:
			// A watcher may safely skip the ordinary update altogether.
			waitForPendingExitSignal(t, watcherDone, "watcher that skipped the ordinary update")
		}
		close(qa.allowExit)
		waitForPendingExitSignal(t, qa.returned, "AgentQA to return before the delayed write")
		waitForPendingExitSignal(t, follow.ctx.Done(), "successor teardown before the delayed write")
		beforeWrite, err := store.GetMessage(root, "s", target)
		require.NoError(t, err)
		require.Equal(t, terminal, beforeWrite.ExecutionContext.ExecutionTerminal)
		live, run, err := queue.GetLiveRun(root, "s")
		require.NoError(t, err)
		require.Empty(t, live)
		require.Empty(t, run)

		releaseUpdate()
		waitForPendingExitSignal(t, watcherDone, "actual stop watcher to return after the write barrier")
		after, err := store.GetMessage(root, "s", target)
		require.NoError(t, err)
		require.True(t, after.IsCompleted)
		require.Equal(t, configHash, after.ExecutionContext.AgentConfigHash)
		require.Equal(t, terminal, after.ExecutionContext.ExecutionTerminal,
			"the late stop watcher cannot replace the confirmed terminal with its old execution snapshot")
		require.EqualValues(t, 1, qa.calls.Load())
	})
}
