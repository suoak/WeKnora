package session

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func newPendingExitRedisPair(t *testing.T) (*stream.RedisStreamManager, *stream.RedisStreamManager) {
	t.Helper()
	server := miniredis.RunT(t)
	newClient := func() *stream.RedisStreamManager {
		manager, err := stream.NewRedisStreamManager(server.Addr(), "", "", 0, "pending-exit-stop", time.Hour)
		require.NoError(t, err)
		t.Cleanup(func() { _ = manager.Close() })
		return manager
	}
	return newClient(), newClient()
}

func waitForPendingExitSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func requirePendingExitMarker(t *testing.T, ctx context.Context, queue *stream.RedisStreamManager,
	message, request string,
) {
	t.Helper()
	live, run, err := queue.GetLiveRun(ctx, "s")
	require.NoError(t, err)
	require.Equal(t, message, live)
	require.Equal(t, request, run)
}

func TestPendingInputStopAfterUnknownStartupExitRestoresAdmission(t *testing.T) {
	for _, mode := range []string{"ack_unknown", "confirmation_unknown"} {
		t.Run(mode, func(t *testing.T) {
			issuer, stopper := newPendingExitRedisPair(t)
			h, root, previous, source, store, fixtureQueue, session := pendingLifecycleFixture(t, mode)
			rows, err := fixtureQueue.ReadSteerEventsStrict(root, "s", "m")
			require.NoError(t, err)
			require.NoError(t, issuer.SetLiveRun(root, "s", "m", "r"))
			require.NoError(t, issuer.AppendSteerEvents(root, "s", "m", rows))
			fault := &pendingRedisStartACK{
				RedisStreamManager: issuer, mode: mode, committed: make(chan struct{}), release: make(chan struct{}),
			}
			h.streamManager = fault
			peer, peerRoot, _, _, _, _, _ := pendingLifecycleFixture(t, "peer")
			peer.streamManager, peer.messageService, peer.sessionService = stopper, store, session
			follow := h.finishAgentQATurn(root, previous, source)
			require.NotNil(t, follow)
			release := func() { fault.once.Do(func() { close(fault.release) }) }
			t.Cleanup(func() {
				defer follow.pendingHandoffCancel()
				release()
				waitForPendingExitSignal(t, follow.ctx.Done(), "issuer cleanup")
			})
			h.startSteerFollowUp(root, follow)
			waitForPendingExitSignal(t, fault.committed, "committed Redis Start")
			release()
			waitForPendingExitSignal(t, follow.ctx.Done(), "issuer exit before HTTP Stop")
			require.Zero(t, session.calls.Load())
			require.EqualValues(t, 1, fault.commits.Load())
			if mode == "ack_unknown" {
				require.EqualValues(t, 1, fault.ackFaults.Load())
				require.Zero(t, fault.confirmations.Load())
			} else {
				require.EqualValues(t, 1, fault.confirmationFaults.Load())
				require.EqualValues(t, 1, fault.confirmations.Load())
			}
			state, err := stopper.LookupPendingInput(peerRoot, "s")
			require.NoError(t, err)
			require.NotNil(t, state)
			require.True(t, state.Issued)
			require.Equal(t, "failed", state.Phase)
			_, target, targetRun := state.Key.IDs()
			requirePendingExitMarker(t, peerRoot, stopper, target, targetRun)

			list := func() (string, []string) {
				response := pendingLifecycleHTTP(peerRoot, t, peer, http.MethodGet, "/sessions/s/steer", "")
				require.Equal(t, http.StatusOK, response.Code)
				var body struct {
					NextAction string `json:"next_action"`
					Items      []struct {
						ID string `json:"steer_id"`
					} `json:"items"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				ids := make([]string, 0, len(body.Items))
				for _, item := range body.Items {
					ids = append(ids, item.ID)
				}
				return body.NextAction, ids
			}
			action, ids := list()
			require.Equal(t, "stop_then_resubmit", action)
			require.Equal(t, []string{"first", "second"}, ids)
			fresh := &qaRequestContext{sessionID: "s"}
			require.Error(t, peer.rejectIfOtherAgentRunLive(peerRoot, fresh))

			response := pendingLifecycleHTTP(peerRoot, t, peer, http.MethodPost,
				"/sessions/s/stop", `{"message_id":"m"}`)
			require.Equal(t, http.StatusOK, response.Code)
			action, ids = list()
			require.Empty(t, ids)
			require.NotEqual(t, "wait_for_stop", action, "the only possible issuer has already exited")
			requirePendingExitMarker(t, peerRoot, stopper, "", "")
			require.NoError(t, peer.rejectIfOtherAgentRunLive(peerRoot, fresh))
			won, err := stopper.StartPendingInput(peerRoot, state.Key, state.Token)
			require.NoError(t, err)
			require.False(t, won, "stopping after an unknown result cannot grant a new attempt")
			require.Zero(t, session.calls.Load())
		})
	}
}

type pendingExitWaitingQA struct {
	*pendingLifecycleSession
	canceled  chan struct{}
	allowExit <-chan struct{}
}

func (s *pendingExitWaitingQA) AgentQA(ctx context.Context, _ *types.QARequest, _ *event.EventBus) error {
	s.calls.Add(1)
	defer close(s.finished)
	s.entered <- ctx
	<-ctx.Done()
	close(s.canceled)
	<-s.allowExit
	return ctx.Err()
}

func TestPendingInputNilScopeSourceStopCancelsIssuedSuccessor(t *testing.T) {
	issuer, stopper := newPendingExitRedisPair(t)
	h, root, previous, source, store, _, session := pendingLifecycleFixture(t, "nil_scope_exit_stop")
	previous.knowledgeScope = nil
	source.assistantMessage.ExecutionContext.KnowledgeScope = nil
	store.row.ExecutionContext.KnowledgeScope = nil
	h.streamManager = issuer
	peer, peerRoot, _, _, _, _, _ := pendingLifecycleFixture(t, "peer")
	peer.streamManager, peer.messageService, peer.sessionService = stopper, store, session
	require.NoError(t, issuer.SetLiveRun(root, "s", "m", "r"))
	require.NoError(t, issuer.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
		steerEventWithDelivery("first", "unscoped successor", steerDeliveryInject),
	}))
	requirePendingExitMarker(t, peerRoot, stopper, "m", "r")

	follow := h.finishAgentQATurn(root, previous, source)
	require.NotNil(t, follow, "a real durable handoff must exist before testing the nil-scope stop")
	require.Nil(t, follow.knowledgeScope)
	require.Nil(t, follow.assistantMessage.ExecutionContext.KnowledgeScope)
	require.NotNil(t, follow.pendingLifecycleKey)
	_, target, targetRun := follow.pendingLifecycleKey.IDs()
	allowExit := make(chan struct{})
	var exitOnce sync.Once
	releaseExit := func() { exitOnce.Do(func() { close(allowExit) }) }
	qa := &pendingExitWaitingQA{pendingLifecycleSession: session, canceled: make(chan struct{}), allowExit: allowExit}
	h.sessionService = qa
	var live context.Context
	t.Cleanup(func() {
		defer follow.pendingHandoffCancel()
		defer releaseExit()
		select {
		case <-follow.ctx.Done():
			return
		default:
		}
		// If the assertion fails before Stop reaches the target, let its actual
		// watcher consume this cleanup event and allow the runner to unwind.
		_ = stopper.AppendEvent(peerRoot, "s", target, interfaces.StreamEvent{
			ID: "fixture-cleanup", Type: types.ResponseType(event.EventStop), Done: true,
		})
		if live != nil {
			waitForPendingExitSignal(t, follow.streamCtx.stopWatcherDone, "cleanup stop watcher")
		}
		releaseExit()
		waitForPendingExitSignal(t, follow.ctx.Done(), "successor cleanup")
	})
	h.startSteerFollowUp(root, follow)
	select {
	case live = <-qa.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("nil-scope successor never entered AgentQA")
	}
	require.NoError(t, live.Err())
	requirePendingExitMarker(t, peerRoot, stopper, target, targetRun)
	issued, err := stopper.LookupPendingInput(peerRoot, "s")
	require.NoError(t, err)
	require.NotNil(t, issued)
	require.Equal(t, *follow.pendingLifecycleKey, issued.Key)
	require.True(t, issued.Issued)
	require.Equal(t, "issued", issued.Phase)

	response := pendingLifecycleHTTP(peerRoot, t, peer, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	for _, id := range []string{"m", target} {
		frames, _, err := stopper.GetEvents(peerRoot, "s", id, 0)
		require.NoError(t, err)
		require.Contains(t, pendingExitFrameTypes(frames), types.ResponseType(event.EventStop), "stop for %s", id)
	}
	waitForPendingExitSignal(t, qa.canceled, "the successor watcher to cancel actual AgentQA")
	require.ErrorIs(t, live.Err(), context.Canceled)
	require.NotNil(t, follow.streamCtx)
	waitForPendingExitSignal(t, follow.streamCtx.stopWatcherDone, "the real stop watcher to finish")
	requirePendingExitMarker(t, peerRoot, stopper, target, targetRun)
	fresh := &qaRequestContext{sessionID: "s"}
	require.Error(t, peer.rejectIfOtherAgentRunLive(peerRoot, fresh), "cancellation is not an exit acknowledgement")
	releaseExit()
	waitForPendingExitSignal(t, qa.finished, "AgentQA to return after cancellation")
	waitForPendingExitSignal(t, follow.ctx.Done(), "the trusted successor to finish teardown")
	require.EqualValues(t, 1, qa.calls.Load())
	requirePendingExitMarker(t, root, issuer, "", "")
	requirePendingExitMarker(t, peerRoot, stopper, "", "")
	require.NoError(t, peer.rejectIfOtherAgentRunLive(peerRoot, fresh))

	newRow := &types.Message{ID: "new-message", SessionID: "s", RequestID: "new-request", Role: "assistant"}
	_, err = store.created.CreateMessage(root, newRow)
	require.NoError(t, err)
	require.NoError(t, issuer.SetLiveRun(root, "s", newRow.ID, newRow.RequestID))
	for _, id := range []string{"m", target} {
		payload, err := json.Marshal(map[string]string{"message_id": id})
		require.NoError(t, err)
		response = pendingLifecycleHTTP(peerRoot, t, peer, http.MethodPost, "/sessions/s/stop", string(payload))
		require.Equal(t, http.StatusOK, response.Code)
		requirePendingExitMarker(t, peerRoot, stopper, newRow.ID, newRow.RequestID)
	}
	frames, _, err := stopper.GetEvents(peerRoot, "s", newRow.ID, 0)
	require.NoError(t, err)
	require.NotContains(t, pendingExitFrameTypes(frames), types.ResponseType(event.EventStop))
}

func pendingExitFrameTypes(frames []interfaces.StreamEvent) []types.ResponseType {
	kinds := make([]types.ResponseType, 0, len(frames))
	for _, frame := range frames {
		kinds = append(kinds, frame.Type)
	}
	return kinds
}
