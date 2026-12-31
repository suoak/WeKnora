package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type pendingUnscopedMessages struct {
	*pendingLifecycleMessages
	clears atomic.Int64
}

func (m *pendingUnscopedMessages) ClearMessageEvidence(ctx context.Context, session, id string) error {
	m.clears.Add(1)
	if m.row.ExecutionContext.KnowledgeScope == nil {
		return access.ErrForbidden
	}
	return m.pendingLifecycleMessages.ClearMessageEvidence(ctx, session, id)
}

func TestPendingInputUnscopedStopKeepsOrdinaryContract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, s, store, queue, _ := pendingLifecycleFixture(t, "ordinary_stop")
		store.row.IsCompleted, s.assistantMessage.IsCompleted = false, false
		store.row.ExecutionContext = types.MessageExecutionContext{}
		s.assistantMessage.ExecutionContext = types.MessageExecutionContext{}
		previous.knowledgeScope = nil
		wrapped := &pendingUnscopedMessages{pendingLifecycleMessages: store}
		h.messageService = wrapped
		response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
		rows, err := queue.ReadSteerEventsStrict(root, "s", "m")
		require.NoError(t, err)
		state, err := queue.LookupPendingInput(root, "s")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.Code)
		require.Zero(t, wrapped.clears.Load(), "ordinary stop never invokes the scoped-only seal")
		require.Nil(t, state, "ordinary stop is not an internal handoff")
		for _, row := range rows {
			require.False(t, steerEventConsumed(row), "retain original teardown ownership")
		}
		bus := event.NewEventBus()
		h.setupStopEventHandler(bus, "s", 1, s.assistantMessage, s.stopByUser)
		watchCtx, cancel := context.WithCancel(root)
		defer cancel()
		watcher := h.startStopWatcher(watchCtx, "s", "m", bus)
		<-watcher
		require.True(t, s.userStopped.Load())
		require.Nil(t, h.finishAgentQATurn(root, previous, s))
		live, run, err := queue.GetLiveRun(root, "s")
		require.NoError(t, err)
		require.Empty(t, live)
		require.Empty(t, run)
		require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}),
			"an actually stopped ordinary turn permits direct POST admission")
	})
}

func pendingBoundaryHTTP(root context.Context, t *testing.T, h *Handler,
	method, path, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.POST("/sessions/:session_id/steer", h.SteerMessage)
	router.DELETE("/sessions/:session_id/steer/:steer_id", h.DeleteSteerMessage)
	router.POST("/sessions/:session_id/steer/:steer_id/inject", h.PromoteSteerMessage)
	req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(root)
	req.Header.Set("Content-Type", "application/json")
	result := httptest.NewRecorder()
	router.ServeHTTP(result, req)
	return result
}

func TestPendingInputPreparedAndUnpreparedSourceSurvivesSteerOperations(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		for _, operation := range []string{"post", "delete", "promote"} {
			name := map[bool]string{false: "before_prepare", true: "prepared"}[prepared] + "/" + operation
			t.Run(name, func(t *testing.T) {
				h, root, previous, s, _, queue, _ := pendingLifecycleFixture(t, "mutation")
				if prepared {
					follow := h.finishAgentQATurn(root, previous, s)
					require.NotNil(t, follow)
					defer follow.pendingHandoffCancel()
				}
				var response *httptest.ResponseRecorder
				switch operation {
				case "post":
					response = pendingBoundaryHTTP(root, t, h, http.MethodPost,
						"/sessions/s/steer", `{"query":"late task"}`)
				case "delete":
					response = pendingBoundaryHTTP(root, t, h, http.MethodDelete, "/sessions/s/steer/first", "")
				case "promote":
					response = pendingBoundaryHTTP(root, t, h, http.MethodPost, "/sessions/s/steer/second/inject", "")
				}
				live, run, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live, "a completed source is still a prepared/retained dependency")
				require.Equal(t, "r", run)
				require.GreaterOrEqual(t, response.Code, http.StatusConflict,
					"mutation cannot authorize new_run or clear the source")
				visible := pendingLifecycleHTTP(root, t, h, http.MethodGet, "/sessions/s/steer", "")
				require.Equal(t, http.StatusOK, visible.Code)
				var body struct {
					Items []struct {
						ID string `json:"steer_id"`
					} `json:"items"`
				}
				require.NoError(t, json.Unmarshal(visible.Body.Bytes(), &body))
				require.Len(t, body.Items, 2)
				require.Equal(t, "first", body.Items[0].ID)
				require.Equal(t, "second", body.Items[1].ID)
			})
		}
	}
}

func TestPendingInputOldStoppedReceiptDoesNotHideNewRunQueue(t *testing.T) {
	h, root, previous, s, store, queue, _ := pendingLifecycleFixture(t, "new_run")
	follow := h.finishAgentQATurn(root, previous, s)
	require.NotNil(t, follow)
	defer follow.pendingHandoffCancel()
	stopped := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, stopped.Code)
	newMessage := &types.Message{ID: "new-message", SessionID: "s", RequestID: "new-request", Role: "assistant"}
	_, err := store.created.CreateMessage(root, newMessage)
	require.NoError(t, err)
	require.NoError(t, queue.SetLiveRun(root, "s", newMessage.ID, newMessage.RequestID))
	require.NoError(t, queue.AppendSteerEvents(root, "s", newMessage.ID, []interfaces.StreamEvent{
		steerEventWithDelivery("new-input", "new queue", steerDeliveryAfter),
	}))
	visible := pendingLifecycleHTTP(root, t, h, http.MethodGet, "/sessions/s/steer", "")
	require.Equal(t, http.StatusOK, visible.Code)
	var body struct {
		Assistant string `json:"assistant_message_id"`
		Items     []struct {
			ID string `json:"steer_id"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(visible.Body.Bytes(), &body))
	require.Equal(t, newMessage.ID, body.Assistant)
	require.Len(t, body.Items, 1)
	require.Equal(t, "new-input", body.Items[0].ID)
}

type pendingRedisStartACK struct {
	*stream.RedisStreamManager
	mode               string
	committed          chan struct{}
	release            chan struct{}
	once               sync.Once
	commits            atomic.Int64
	confirmations      atomic.Int64
	confirmationFaults atomic.Int64
	ackFaults          atomic.Int64
	confirmed          chan struct{}
	confirmRelease     chan struct{}
	confirmOnce        sync.Once
}

func (q *pendingRedisStartACK) StartPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	won, err := q.RedisStreamManager.StartPendingInput(ctx, key, token)
	if won {
		q.commits.Add(1)
		close(q.committed)
		<-q.release
		if q.mode == "ack_unknown" {
			q.ackFaults.Add(1)
			return false, errors.New("fixture committed start acknowledgement lost")
		}
	}
	return won, err
}

func (q *pendingRedisStartACK) ConfirmPendingInputStartup(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	q.confirmations.Add(1)
	if q.mode == "confirmation_unknown" {
		q.confirmationFaults.Add(1)
		return false, errors.New("fixture persistent confirmation unavailable")
	}
	checker, ok := any(q.RedisStreamManager).(interface {
		ConfirmPendingInputStartup(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	if !ok {
		return false, errors.New("confirmation capability absent on comparison head")
	}
	won, err := checker.ConfirmPendingInputStartup(ctx, key, token)
	if won && q.mode == "stop_after_confirmation" {
		close(q.confirmed)
		<-q.confirmRelease
	}
	return won, err
}

func (q *pendingRedisStartACK) GetEvents(ctx context.Context, session, message string, offset int) (
	[]interfaces.StreamEvent, int, error,
) {
	rows, next, err := q.RedisStreamManager.GetEvents(ctx, session, message, offset)
	out := make([]interfaces.StreamEvent, 0, len(rows))
	// This test intentionally prevents a local stop watcher from deciding the
	// result: only the independent client's committed backend fence can win.
	for _, row := range rows {
		if row.Type != types.ResponseType(event.EventStop) {
			out = append(out, row)
		}
	}
	return out, next, err
}

func TestPendingInputRedisHTTPStopDuringStartAcknowledgement(t *testing.T) {
	for _, mode := range []string{
		"stop_before_ack", "ack_unknown", "confirmation_unknown", "normal_ack", "stop_after_confirmation",
	} {
		t.Run(mode, func(t *testing.T) {
			mini := miniredis.RunT(t)
			a, err := stream.NewRedisStreamManager(mini.Addr(), "", "", 0, "handoff-boundary", time.Hour)
			require.NoError(t, err)
			t.Cleanup(func() { _ = a.Close() })
			b, err := stream.NewRedisStreamManager(mini.Addr(), "", "", 0, "handoff-boundary", time.Hour)
			require.NoError(t, err)
			t.Cleanup(func() { _ = b.Close() })
			h, root, previous, s, store, oldQueue, session := pendingLifecycleFixture(t, mode)
			rows, err := oldQueue.ReadSteerEventsStrict(root, "s", "m")
			require.NoError(t, err)
			require.NoError(t, a.SetLiveRun(root, "s", "m", "r"))
			require.NoError(t, a.AppendSteerEvents(root, "s", "m", rows))
			blocked := &pendingRedisStartACK{
				RedisStreamManager: a, mode: mode, committed: make(chan struct{}), release: make(chan struct{}),
				confirmed: make(chan struct{}), confirmRelease: make(chan struct{}),
			}
			h.streamManager = blocked
			peer, peerRoot, _, _, _, _, _ := pendingLifecycleFixture(t, "peer")
			peer.streamManager, peer.messageService, peer.sessionService = b, store, session
			follow := h.finishAgentQATurn(root, previous, s)
			require.NotNil(t, follow)
			defer follow.pendingHandoffCancel()
			release := func() { blocked.once.Do(func() { close(blocked.release) }) }
			defer release()
			releaseConfirm := func() { blocked.confirmOnce.Do(func() { close(blocked.confirmRelease) }) }
			defer releaseConfirm()
			h.startSteerFollowUp(root, follow)
			select {
			case <-blocked.committed:
			case <-time.After(5 * time.Second):
				t.Fatal("actual Redis startup did not reach its post-commit ACK barrier")
			}
			state, err := b.LookupPendingInput(peerRoot, "s")
			require.NoError(t, err)
			require.NotNil(t, state)
			require.True(t, state.Issued)
			require.Equal(t, int64(1), blocked.commits.Load())
			if mode == "stop_after_confirmation" {
				release()
				select {
				case <-blocked.confirmed:
				case <-time.After(5 * time.Second):
					t.Fatal("the real read-only entry arbitration was not reached")
				}
				require.Zero(t, session.calls.Load(), "the native check is not physical AgentQA entry")
			}
			if mode == "stop_before_ack" || mode == "stop_after_confirmation" {
				response := pendingLifecycleHTTP(peerRoot, t, peer, http.MethodPost,
					"/sessions/s/stop", `{"message_id":"m"}`)
				require.Equal(t, http.StatusOK, response.Code)
				state, err = b.LookupPendingInput(peerRoot, "s")
				require.NoError(t, err)
				require.Equal(t, "stopped", state.Phase)
				_, target, targetRun := state.Key.IDs()
				live, run, err := b.GetLiveRun(peerRoot, "s")
				require.NoError(t, err)
				require.Equal(t, target, live, "a blocked startup ACK is not an exit acknowledgement")
				require.Equal(t, targetRun, run)
				require.Error(t, peer.rejectIfOtherAgentRunLive(peerRoot, &qaRequestContext{sessionID: "s"}))
				require.Contains(t, response.Body.String(), "Stop requested")
				mutation := pendingBoundaryHTTP(peerRoot, t, peer, http.MethodPost,
					"/sessions/s/steer", `{"query":"must not clear pending stop"}`)
				require.Equal(t, http.StatusConflict, mutation.Code)
				live, run, err = b.GetLiveRun(peerRoot, "s")
				require.NoError(t, err)
				require.Equal(t, target, live)
				require.Equal(t, targetRun, run)
			}
			require.NoError(t, follow.ctx.Err(), "the second client shares no local cancellation chain")
			release()
			releaseConfirm()
			select {
			case <-follow.ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("trusted QA teardown did not finish after releasing ACK")
			}
			if follow.streamCtx != nil {
				select {
				case <-follow.streamCtx.stopWatcherDone:
				case <-time.After(5 * time.Second):
					t.Fatal("stop watcher was not reclaimed")
				}
			}
			wantEntries := int64(0)
			if mode == "normal_ack" || mode == "stop_after_confirmation" {
				wantEntries = 1
			}
			if mode != "ack_unknown" {
				require.Equal(t, int64(1), blocked.confirmations.Load(), "the entry hook was actually called once")
			}
			if mode == "confirmation_unknown" {
				require.Equal(t, int64(1), blocked.confirmationFaults.Load(), "the failure was actually injected")
			}
			if mode == "ack_unknown" {
				require.Equal(t, int64(1), blocked.ackFaults.Load())
				require.Zero(t, blocked.confirmations.Load())
			}
			require.Equal(t, wantEntries, session.calls.Load(),
				"entry check before Stop may enter; an earlier Stop or unknown check grants none")
			if mode == "ack_unknown" || mode == "confirmation_unknown" {
				visible := pendingLifecycleHTTP(peerRoot, t, peer, http.MethodGet, "/sessions/s/steer", "")
				require.Equal(t, http.StatusOK, visible.Code)
				var body struct {
					Items []struct {
						ID string `json:"steer_id"`
					} `json:"items"`
				}
				require.NoError(t, json.Unmarshal(visible.Body.Bytes(), &body))
				require.Len(t, body.Items, 2)
				require.Equal(t, "first", body.Items[0].ID)
				require.Equal(t, "second", body.Items[1].ID)
				retained, err := b.LookupPendingInput(peerRoot, "s")
				require.NoError(t, err)
				require.NotNil(t, retained)
				require.Equal(t, state.Key, retained.Key, "unknown entry retains the same stable identity")
				require.Equal(t, state.Token, retained.Token)
				won, err := b.StartPendingInput(peerRoot, state.Key, state.Token)
				require.NoError(t, err)
				require.False(t, won, "unknown acknowledgement cannot grant a second entry")
				require.Nil(t, h.finishAgentQATurn(root, previous, s))
				require.Equal(t, int64(1), blocked.commits.Load())
				require.Equal(t, 2, store.created.n)
			}
		})
	}
}

func TestPendingInputFinalCompletionReleasesDirectAdmission(t *testing.T) {
	h, root, previous, source, store, queue, _ := pendingLifecycleFixture(t, "last_completion")
	removed, err := queue.DeleteSteerEvent(root, "s", "m", "second")
	require.NoError(t, err)
	require.True(t, removed)
	follow := h.finishAgentQATurn(root, previous, source)
	require.NotNil(t, follow)
	defer follow.pendingHandoffCancel()
	require.NoError(t, h.issuePendingStartup(follow.ctx, follow, follow.buildQARequest()))
	h.messageService = &pendingCompletionMessages{pendingLifecycleMessages: store}
	completed := &sseStreamContext{asyncCtx: follow.ctx, assistantMessage: follow.assistantMessage}
	doc := h.knowledgeService.(streamProofDocuments).row
	completed.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		return types.References{{
			KnowledgeID: doc.ID, KnowledgeBaseID: doc.KnowledgeBaseID,
			Metadata: map[string]string{
				"tenant_id": "2", "web_source_updated_at": doc.UpdatedAt.Format(time.RFC3339Nano),
			},
		}}, nil
	})
	require.Nil(t, h.finishAgentQATurn(root, follow, completed))
	row, err := h.messageService.GetMessage(root, "s", follow.assistantMessage.ID)
	require.NoError(t, err)
	require.True(t, row.IsCompleted)
	require.True(t, row.ExecutionContext.KnowledgeEvidenceVerified)
	live, run, err := queue.GetLiveRun(root, "s")
	require.NoError(t, err)
	require.Empty(t, live)
	require.Empty(t, run)
	require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}),
		"direct POST admission does not require a prior steer GET to clear stale state")
}

type pendingOrdinaryQueue struct {
	*pendingLifecycleQueue
	lifecycleStops atomic.Int64
}

func (q *pendingOrdinaryQueue) StopPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	row interfaces.StreamEvent,
) (*interfaces.PendingInputState, bool, error) {
	q.lifecycleStops.Add(1)
	return q.pendingLifecycleQueue.StopPendingInput(ctx, key, row)
}

func TestPendingInputActiveOrdinaryStopUsesOriginalTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, req, _, store, queue, session := pendingLifecycleFixture(t, "active_ordinary")
		store.row.IsCompleted, req.assistantMessage.IsCompleted = false, false
		store.row.ExecutionContext = types.MessageExecutionContext{}
		req.assistantMessage.ExecutionContext = types.MessageExecutionContext{}
		req.knowledgeScope = nil
		req.skipSSE = true
		req.userMessageID = "existing-user"
		req.query, req.userInput = "ordinary task", "ordinary task"
		wrapped := &pendingUnscopedMessages{pendingLifecycleMessages: store}
		tracked := &pendingOrdinaryQueue{pendingLifecycleQueue: queue}
		h.messageService, h.streamManager = wrapped, tracked
		session.waitForStop = true
		finished := make(chan struct{})
		defer func() {
			select {
			case <-finished:
				if req.streamCtx == nil {
					return
				}
				select {
				case <-req.streamCtx.stopWatcherDone:
					return
				default:
				}
			default:
			}
			// Only cleanup after observations/fatal assertions: never use this
			// cancellation to establish the successful-stop assertions below.
			_ = queue.AppendEvent(root, "s", "m", interfaces.StreamEvent{
				ID: "fixture-cleanup", Type: types.ResponseType(event.EventStop), Done: true,
			})
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				if req.streamCtx != nil && req.streamCtx.cancel != nil {
					req.streamCtx.cancel()
				}
			}
		}()
		go func() { h.executeQA(req, qaModeAgent, false); close(finished) }()
		synctest.Wait()
		var live context.Context
		select {
		case live = <-session.entered:
		default:
			t.Fatal("the ordinary AgentQA service was not actually entered")
		}
		require.NoError(t, live.Err())
		require.NotNil(t, req.streamCtx)
		require.False(t, req.streamCtx.pendingInputFailure.Load())
		require.False(t, req.streamCtx.pendingInputDenied.Load())
		require.Nil(t, req.streamCtx.getFailureTerminal())
		require.False(t, store.row.IsCompleted)
		require.Nil(t, store.row.ExecutionContext.ExecutionTerminal)
		response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
		require.Equal(t, http.StatusOK, response.Code)
		require.Zero(t, tracked.lifecycleStops.Load(), "ordinary scope branches before lifecycle CAS")
		require.Zero(t, wrapped.clears.Load(), "no scoped seal on the ordinary route")
		rows, err := queue.ReadSteerEventsStrict(root, "s", "m")
		require.NoError(t, err)
		require.Len(t, rows, 2)
		for _, row := range rows {
			require.False(t, steerEventConsumed(row), "HTTP appends stop before teardown discards the queue")
		}
		<-finished
		synctest.Wait()
		require.ErrorIs(t, live.Err(), context.Canceled)
		require.True(t, req.streamCtx.userStopped.Load())
		require.True(t, store.row.IsCompleted)
		require.Positive(t, store.indexCalls.Load(), "ordinary completion reaches the index fixture")
		require.Equal(t, uint64(1), store.indexTenant.Load(), "index context stays in the session owner's tenant")
		rows, err = queue.ReadSteerEventsStrict(root, "s", "m")
		require.NoError(t, err)
		for _, row := range rows {
			require.True(t, steerEventConsumed(row))
		}
		state, err := queue.LookupPendingInput(root, "s")
		require.NoError(t, err)
		require.Nil(t, state)
		liveID, run, err := queue.GetLiveRun(root, "s")
		require.NoError(t, err)
		require.Empty(t, liveID)
		require.Empty(t, run)
		require.NoError(t, h.rejectIfOtherAgentRunLive(root, &qaRequestContext{sessionID: "s"}))
		select {
		case <-req.streamCtx.stopWatcherDone:
		default:
			t.Fatal("ordinary stop watcher was not reclaimed through the real stop path")
		}
		require.Equal(t, int64(1), session.calls.Load())
	})
}

type pendingMissingFailureTerminal struct {
	interfaces.MessageService
	interfaces.MessageStreamEvidenceService
}

func TestPendingInputScopedStopMissingCapabilityRetainsQueue(t *testing.T) {
	for _, sealOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "no_scoped_seal", true: "no_failure_terminal"}[sealOnly], func(t *testing.T) {
			h, root, previous, s, store, queue, _ := pendingLifecycleFixture(t, "missing_capability")
			follow := h.finishAgentQATurn(root, previous, s)
			require.NotNil(t, follow)
			defer follow.pendingHandoffCancel()
			before, err := queue.ReadSteerEventsStrict(root, "s", "m")
			require.NoError(t, err)
			tracked := &pendingOrdinaryQueue{pendingLifecycleQueue: queue}
			h.streamManager = tracked
			sourceBefore, _, err := queue.GetEvents(root, "s", "m", 0)
			require.NoError(t, err)
			targetBefore, _, err := queue.GetEvents(root, "s", follow.assistantMessage.ID, 0)
			require.NoError(t, err)
			rowBefore, err := store.GetMessageStreamAuth(root, "s", follow.assistantMessage.ID)
			require.NoError(t, err)
			clearsBefore, finalizesBefore := store.clears, store.finalizeCalls
			updatesBefore := store.messageUpdates
			sourceRowBefore, err := store.GetMessageStreamAuth(root, "s", "m")
			require.NoError(t, err)
			if sealOnly {
				h.messageService = &pendingMissingFailureTerminal{
					MessageService: store, MessageStreamEvidenceService: store,
				}
			} else {
				h.messageService = &struct{ interfaces.MessageService }{MessageService: store}
			}
			response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.Zero(t, tracked.lifecycleStops.Load())
			after, err := queue.ReadSteerEventsStrict(root, "s", "m")
			require.NoError(t, err)
			require.Equal(t, before, after, "missing capability cannot consume the prepared input")
			sourceAfter, _, err := queue.GetEvents(root, "s", "m", 0)
			require.NoError(t, err)
			targetAfter, _, err := queue.GetEvents(root, "s", follow.assistantMessage.ID, 0)
			require.NoError(t, err)
			require.Equal(t, sourceBefore, sourceAfter, "no source Stop was appended")
			require.Equal(t, targetBefore, targetAfter, "no target Stop was appended")
			rowAfter, err := store.GetMessageStreamAuth(root, "s", follow.assistantMessage.ID)
			require.NoError(t, err)
			require.Equal(t, rowBefore, rowAfter)
			require.Equal(t, clearsBefore, store.clears)
			require.Equal(t, finalizesBefore, store.finalizeCalls)
			require.Equal(t, updatesBefore, store.messageUpdates)
			sourceRowAfter, err := store.GetMessageStreamAuth(root, "s", "m")
			require.NoError(t, err)
			require.Equal(t, sourceRowBefore, sourceRowAfter)
			state, err := queue.LookupPendingInput(root, "s")
			require.NoError(t, err)
			require.Equal(t, "prepared", state.Phase)
			live, run, err := queue.GetLiveRun(root, "s")
			require.NoError(t, err)
			require.Equal(t, "m", live)
			require.Equal(t, "r", run)
		})
	}
}
