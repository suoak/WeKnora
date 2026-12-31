package session

import (
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func TestPendingInputSourceExitBeforeUnpreparedStopRestoresAdmission(t *testing.T) {
	for _, first := range []string{"exit", "stop"} {
		t.Run(first, func(t *testing.T) {
			h, root, previous, source, _, queue, session := pendingLifecycleFixture(t, "retained_source")
			source.pendingInputDenied.Store(true) // A real owning exit retains input without preparing a child.
			stop := func() {
				response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
				require.Equal(t, http.StatusOK, response.Code)
			}
			if first == "stop" {
				stop()
				require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
			}
			require.Nil(t, h.finishAgentQATurn(root, previous, source))
			if first == "exit" {
				require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
				stop()
			}
			live, run, err := queue.GetLiveRun(root, "s")
			require.NoError(t, err)
			require.Empty(t, live)
			require.Empty(t, run)
			require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
			require.Zero(t, session.calls.Load())
		})
	}
}

func TestPendingInputExpiredRedisMarkerRetainsUnconfirmedStop(t *testing.T) {
	server := miniredis.RunT(t)
	manager, err := stream.NewRedisStreamManager(server.Addr(), "", "", 0, "pending-marker-expiry", time.Hour)
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Close() })
	h, root, previous, source, store, fixtureQueue, session := pendingLifecycleFixture(t, "expired_marker")
	rows, err := fixtureQueue.ReadSteerEventsStrict(root, "s", "m")
	require.NoError(t, err)
	require.NoError(t, manager.SetLiveRun(root, "s", "m", "r"))
	require.NoError(t, manager.AppendSteerEvents(root, "s", "m", rows))
	h.streamManager = manager
	follow := h.finishAgentQATurn(root, previous, source)
	require.NotNil(t, follow)
	defer follow.pendingHandoffCancel()
	require.NoError(t, h.issuePendingStartup(follow.ctx, follow, follow.buildQARequest()))
	gate := interfaces.PendingInputLifecycle(manager)
	require.NoError(t, gate.FinishPendingInput(root, *follow.pendingLifecycleKey, follow.pendingLifecycleToken, false))
	fault := &pendingStopPersistenceFault{
		pendingLifecycleMessages: store, target: follow.assistantMessage.ID, mode: "finalize_failure",
	}
	fault.armed.Store(true)
	h.messageService = fault
	response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.EqualValues(t, 1, fault.hits.Load())
	server.SetTTL("pending-marker-expiry:s:live-run", time.Second)
	server.FastForward(time.Second) // Expire only the independently retained marker key.
	live, run, err := manager.GetLiveRun(root, "s")
	require.NoError(t, err)
	require.Empty(t, live)
	require.Empty(t, run)
	state, err := gate.LookupPendingInput(root, "s")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, "stopped", state.Phase)
	require.Equal(t, *follow.pendingLifecycleKey, state.Key)
	require.Error(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
	response = pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
	require.NoError(t, manager.SetLiveRun(root, "s", "new-message", "new-run"))
	response = pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	live, run, err = manager.GetLiveRun(root, "s")
	require.NoError(t, err)
	require.Equal(t, "new-message", live)
	require.Equal(t, "new-run", run)
	require.Zero(t, session.calls.Load())
}

func TestPendingInputTrustedStopWatcherPreservesPersistedTerminalAndConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, source, store, queue, session := pendingLifecycleFixture(t, "nil_scope_watcher")
		previous.knowledgeScope = nil
		source.assistantMessage.ExecutionContext.KnowledgeScope = nil
		store.row.ExecutionContext.KnowledgeScope = nil
		for _, id := range []string{"first", "second"} {
			_, err := queue.DeleteSteerEvent(root, "s", "m", id)
			require.NoError(t, err)
		}
		require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
			steerEventWithDelivery("first", "ordinary successor", steerDeliveryInject),
		}))
		follow := h.finishAgentQATurn(root, previous, source)
		require.NotNil(t, follow)
		allowExit := make(chan struct{})
		var release sync.Once
		qa := &pendingExitWaitingQA{
			pendingLifecycleSession: session, canceled: make(chan struct{}), allowExit: allowExit,
		}
		h.sessionService = qa
		t.Cleanup(func() {
			release.Do(func() { close(allowExit) })
			follow.pendingHandoffCancel()
		})
		h.startSteerFollowUp(root, follow)
		synctest.Wait()
		select {
		case ctx := <-qa.entered:
			require.NoError(t, ctx.Err())
		default:
			t.Fatal("the trusted nil-scope successor did not enter real AgentQA")
		}
		store.mu.Lock()
		store.created.byID[follow.assistantMessage.ID].ExecutionContext.AgentConfigHash = "persisted-config"
		store.mu.Unlock()
		follow.assistantMessage.ExecutionContext.AgentConfigHash = "stale-draft"
		response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
		require.Equal(t, http.StatusOK, response.Code)
		synctest.Wait()
		<-qa.canceled
		<-follow.streamCtx.stopWatcherDone
		stored, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
		require.NoError(t, err)
		require.NotNil(t, stored.ExecutionContext.ExecutionTerminal)
		require.Equal(t, "cancelled", stored.ExecutionContext.ExecutionTerminal.Code)
		require.Equal(t, follow.requestID, stored.ExecutionContext.ExecutionTerminal.RequestID)
		require.Equal(t, "persisted-config", stored.ExecutionContext.AgentConfigHash)
		release.Do(func() { close(allowExit) })
		<-follow.ctx.Done()
		synctest.Wait()
	})
}
