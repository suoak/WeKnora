package session

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type pendingSuccessfulQA struct{ *pendingLifecycleSession }

func (s *pendingSuccessfulQA) AgentQA(ctx context.Context, qa *types.QARequest, bus *event.EventBus) error {
	s.calls.Add(1)
	defer close(s.finished)
	s.entered <- ctx
	if err := bus.Emit(ctx, event.Event{
		ID: "success-answer", Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: "complete ordinary answer", Done: true},
	}); err != nil {
		return err
	}
	return bus.Emit(ctx, event.Event{
		ID: "success-complete", Type: event.EventAgentComplete,
		Data: event.AgentCompleteData{MessageID: qa.AssistantMessageID, FinalAnswer: "complete ordinary answer"},
	})
}

func TestPendingInputSuccessfulNilScopeIgnoresLateSourceAndTargetStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, source, store, queue, session := pendingLifecycleFixture(t, "successful_nil_scope")
		previous.knowledgeScope = nil
		source.assistantMessage.ExecutionContext.KnowledgeScope = nil
		store.row.ExecutionContext.KnowledgeScope = nil
		for _, id := range []string{"first", "second"} {
			_, err := queue.DeleteSteerEvent(root, "s", "m", id)
			require.NoError(t, err)
		}
		require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
			steerEventWithDelivery("first", "ordinary task", steerDeliveryInject),
		}))
		follow := h.finishAgentQATurn(root, previous, source)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		qa := &pendingSuccessfulQA{pendingLifecycleSession: session}
		h.sessionService = qa
		h.startSteerFollowUp(root, follow)
		<-follow.ctx.Done()
		synctest.Wait()
		state, err := queue.LookupPendingInput(root, "s")
		require.NoError(t, err)
		require.NotNil(t, state)
		require.Equal(t, "complete", state.Phase)
		before, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
		require.NoError(t, err)
		require.True(t, before.IsCompleted)
		require.Nil(t, before.ExecutionContext.ExecutionTerminal)
		require.Equal(t, "complete ordinary answer", before.Content)
		ids := []string{"m", follow.assistantMessage.ID}
		originalFrames := make(map[string][]interfaces.StreamEvent, len(ids))
		for _, id := range ids {
			frames, _, err := queue.GetEvents(root, "s", id, 0)
			require.NoError(t, err)
			originalFrames[id] = frames
		}
		for _, id := range ids {
			response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"`+id+`"}`)
			require.Equal(t, http.StatusOK, response.Code)
			for _, streamID := range ids {
				framesAfter, _, err := queue.GetEvents(root, "s", streamID, 0)
				require.NoError(t, err)
				require.Equal(t, originalFrames[streamID], framesAfter, "neither stream changes after either late Stop")
			}
			after, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
			require.NoError(t, err)
			require.Equal(t, before, after, "a completed successful unscoped row never acquires a failure terminal")
			state, err = queue.LookupPendingInput(root, "s")
			require.NoError(t, err)
			require.Equal(t, "complete", state.Phase)
		}
		require.Equal(t, int64(1), qa.calls.Load())
	})
}

type pendingStopPersistenceFault struct {
	*pendingLifecycleMessages
	target, mode string
	armed        atomic.Bool
	hits         atomic.Int64
}

func (m *pendingStopPersistenceFault) ClearMessageEvidence(ctx context.Context, session, id string) error {
	if id == m.target && m.mode == "clear_failure" && m.armed.CompareAndSwap(true, false) {
		m.hits.Add(1)
		return errors.New("fixture clear failed")
	}
	return m.pendingLifecycleMessages.ClearMessageEvidence(ctx, session, id)
}

func (m *pendingStopPersistenceFault) FinalizeMessageFailure(ctx context.Context,
	session, id, request string, payload []byte,
) error {
	if id == m.target && m.mode != "clear_failure" && m.armed.CompareAndSwap(true, false) {
		m.hits.Add(1)
		if m.mode == "finalize_unknown" {
			if err := m.pendingLifecycleMessages.FinalizeMessageFailure(
				ctx, session, id, request, payload); err != nil {
				return err
			}
		}
		return errors.New("fixture failure finalization unavailable")
	}
	return m.pendingLifecycleMessages.FinalizeMessageFailure(ctx, session, id, request, payload)
}

func TestPendingInputStopPersistenceFailureRetainsAdmissionUntilBoundRetry(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, mode := range []string{"clear_failure", "finalize_failure", "finalize_unknown"} {
			for _, exitFirst := range []bool{false, true} {
				name := backend + "/" + mode + map[bool]string{false: "/stop_first", true: "/exit_first"}[exitFirst]
				t.Run(name, func(t *testing.T) {
					h, root, previous, source, store, fixtureQueue, session := pendingLifecycleFixture(t, mode)
					var manager interfaces.StreamManager = fixtureQueue
					if backend == "redis" {
						issuer, _ := newPendingExitRedisPair(t)
						rows, err := fixtureQueue.ReadSteerEventsStrict(root, "s", "m")
						require.NoError(t, err)
						require.NoError(t, issuer.SetLiveRun(root, "s", "m", "r"))
						require.NoError(t, issuer.AppendSteerEvents(root, "s", "m", rows))
						manager = issuer
					}
					h.streamManager = manager
					follow := h.finishAgentQATurn(root, previous, source)
					require.NotNil(t, follow)
					defer follow.pendingHandoffCancel()
					require.NoError(t, h.issuePendingStartup(follow.ctx, follow, follow.buildQARequest()))
					gate := manager.(interfaces.PendingInputLifecycle)
					key, token := *follow.pendingLifecycleKey, follow.pendingLifecycleToken
					if exitFirst {
						require.NoError(t, gate.FinishPendingInput(root, key, token, false))
					}
					fault := &pendingStopPersistenceFault{
						pendingLifecycleMessages: store, target: follow.assistantMessage.ID, mode: mode,
					}
					fault.armed.Store(true)
					h.messageService = fault
					response := pendingLifecycleHTTP(root, t, h,
						http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
					require.Equal(t, http.StatusServiceUnavailable, response.Code)
					require.Equal(t, int64(1), fault.hits.Load(), "the intended persistence failure actually occurred")
					stored, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					require.Equal(t, follow.requestID, stored.RequestID)
					terminalBeforeRetry := types.CloneMessageExecutionTerminal(
						stored.ExecutionContext.ExecutionTerminal)
					switch mode {
					case "clear_failure":
						require.False(t, stored.IsCompleted, "failed clear did not seal the actual stored row")
						require.Nil(t, stored.ExecutionContext.ExecutionTerminal)
					case "finalize_failure":
						require.True(t, stored.IsCompleted)
						require.Nil(t, stored.ExecutionContext.ExecutionTerminal, "seal alone is not a durable failure")
					case "finalize_unknown":
						require.True(t, stored.IsCompleted)
						require.NotNil(t, stored.ExecutionContext.ExecutionTerminal)
						require.Equal(t, follow.requestID, stored.ExecutionContext.ExecutionTerminal.RequestID)
						require.Equal(t, "cancelled", stored.ExecutionContext.ExecutionTerminal.Code)
					}
					require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}),
						"a 503 never releases admission, including an already recorded invocation exit")
					require.NoError(t, gate.FinishPendingInput(root, key, token, false))
					live, run, err := manager.GetLiveRun(root, "s")
					require.NoError(t, err)
					require.Equal(t, follow.assistantMessage.ID, live,
						"exit alone cannot release an unconfirmed SQL stop")
					require.Equal(t, follow.requestID, run)
					require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
					retained, err := gate.LookupPendingInput(root, "s")
					require.NoError(t, err)
					require.NotNil(t, retained)
					require.Equal(t, key, retained.Key)
					require.Equal(t, token, retained.Token)
					retry := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
					require.Equal(t, http.StatusOK, retry.Code)
					live, run, err = manager.GetLiveRun(root, "s")
					require.NoError(t, err)
					require.Empty(t, live)
					require.Empty(t, run)
					require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
					row, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
					require.NoError(t, err)
					require.True(t, row.IsCompleted)
					require.NotNil(t, row.ExecutionContext.ExecutionTerminal)
					require.Equal(t, types.MessageExecutionTerminalStateFailed,
						row.ExecutionContext.ExecutionTerminal.State)
					require.Equal(t, follow.requestID, row.RequestID)
					require.Equal(t, follow.requestID, row.ExecutionContext.ExecutionTerminal.RequestID)
					if mode == "finalize_unknown" {
						require.Equal(t, terminalBeforeRetry, row.ExecutionContext.ExecutionTerminal)
					}
					reconciled, err := gate.LookupPendingInput(root, "s")
					require.NoError(t, err)
					require.NotNil(t, reconciled)
					require.Equal(t, key, reconciled.Key)
					require.Equal(t, token, reconciled.Token)
					won, err := gate.StartPendingInput(root, key, token)
					require.NoError(t, err)
					require.False(t, won)
					require.Zero(t, session.calls.Load(), "reconciling SQL confirmation never restarts a model")
					require.Equal(t, 2, store.created.n)
					require.Equal(t, int64(1), fault.hits.Load())
				})
			}
		}
	}
}
