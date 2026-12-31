package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type pendingHandoffMessages struct {
	*streamProofMessages
	created *steerPersistingMessageStub
	mu      sync.Mutex
	unknown bool
}

func TestPendingInputMappedForbiddenKeepsRealProducerProvenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, s, messages, _, _, refs := scopedStreamFixture(t)
		store := &pendingHandoffMessages{streamProofMessages: messages, created: &steerPersistingMessageStub{}}
		queue := &pendingHandoffQueue{MemoryStreamManager: stream.NewMemoryStreamManager()}
		h.messageService, h.streamManager = store, queue
		s.asyncCtx, s.cancel = context.WithCancel(root)
		defer s.cancel()
		s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
		producer := &scopedProofStreamManager{StreamManager: queue, handler: h, stream: s, tenant: 1}
		bus := event.NewEventBus()
		s.streamHandler = NewAgentStreamHandler(s.asyncCtx, "s", "m", "r", 1,
			s.assistantMessage.CreatedAt, s.assistantMessage, producer, bus, nil, nil, nil)
		s.streamHandler.streamContext = s
		s.streamHandler.Subscribe()
		require.NoError(t, queue.SetLiveRun(root, "s", "m", "r"))
		require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
			steerEventWithDelivery("first", "new explicit task", steerDeliveryInject),
		}))
		start := time.Now()
		var pending atomic.Bool
		phase, window := answerwindow.New(s.asyncCtx, s.asyncCtx, start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true,
			func(context.Context) (bool, error) { return pending.Load(), nil })
		defer window.Close()
		time.Sleep(160 * time.Second)
		require.NoError(t, producer.AppendEvent(phase, "s", "m", interfaces.StreamEvent{
			Type: types.ResponseTypeAnswer, Content: "first authorized body",
		}))
		require.NoError(t, window.AuthorizedBody(time.Now()))
		time.Sleep(30 * time.Second)
		pending.Store(true)
		err := producer.AppendEvent(phase, "s", "m", interfaces.StreamEvent{
			Type: types.ResponseTypeAnswer, Content: "must not publish over new input",
		})
		require.ErrorIs(t, err, access.ErrForbidden, "preserve the original public error mapping")
		require.True(t, s.pendingInputFailure.Load(), "the real producer observed the raw control cause")
		require.False(t, s.pendingInputDenied.Load())
		require.Error(t, s.asyncCtx.Err())
		// The engine may only see that producer's public Forbidden. Its error
		// frame must not manufacture a raw denial and discard the queued task.
		require.NoError(t, bus.Emit(root, event.Event{Type: event.EventError, Data: event.ErrorData{
			Stage: "agent_execution", ErrorCode: "access_denied", Error: "fixture public mapped failure",
		}}))
		require.True(t, s.pendingInputFailure.Load())
		require.False(t, s.pendingInputDenied.Load())
		previous := &qaRequestContext{
			ctx: root, sessionID: "s", requestID: "r",
			session: &types.Session{ID: "s", TenantID: 1}, assistantMessage: s.assistantMessage,
			knowledgeScope: s.assistantMessage.ExecutionContext.KnowledgeScope.Clone(),
		}
		follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		require.NoError(t, follow.ctx.Err(), "the new explicitly queued task has its own fresh admitted context")
		require.Equal(t, "new explicit task", follow.query)
		require.Equal(t, 2, store.created.n)
		require.Zero(t, queue.compatibility)
	})
}

func (s *pendingHandoffMessages) CreateMessage(ctx context.Context, row *types.Message) (*types.Message, error) {
	return s.created.CreateMessage(ctx, row)
}

func (s *pendingHandoffMessages) GetMessage(ctx context.Context, session, id string) (*types.Message, error) {
	if id == s.row.ID {
		return s.GetMessageStreamAuth(ctx, session, id)
	}
	return s.created.GetMessage(ctx, session, id)
}

func (s *pendingHandoffMessages) DeleteMessage(ctx context.Context, session, id string) error {
	return s.created.DeleteMessage(ctx, session, id)
}

func (s *pendingHandoffMessages) PersistPendingInputPair(ctx context.Context, key interfaces.PendingInputKey,
	user, assistant *types.Message,
) (*types.Message, *types.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source := s.row
	if key.SourceMessage != source.ID {
		source = s.created.byID[key.SourceMessage]
	}
	if user.ID == "" || assistant.ID == "" || source == nil || source.ID != key.SourceMessage ||
		source.RequestID != key.SourceRun || source.SessionID != key.SessionID || source.Role != "assistant" {
		return nil, nil, access.ErrForbidden
	}
	if s.created.byID != nil && s.created.byID[user.ID] != nil && s.created.byID[assistant.ID] != nil {
		return s.created.byID[user.ID], s.created.byID[assistant.ID], nil
	}
	u, err := s.created.CreateMessage(ctx, user)
	if err != nil {
		return nil, nil, err
	}
	a, err := s.created.CreateMessage(ctx, assistant)
	if err != nil {
		return nil, nil, err
	}
	if s.unknown {
		return nil, nil, errors.New("fixture pair acknowledgement unknown")
	}
	return u, a, nil
}

type pendingHandoffQueue struct {
	*stream.MemoryStreamManager
	mode                            string
	stopReads, compatibility, marks int
	afterClaim                      func()
}

func (q *pendingHandoffQueue) PendingInputStopped(ctx context.Context, session, message string) (bool, error) {
	if _, _, err := q.GetEvents(ctx, session, message, 0); err != nil {
		return false, err
	}
	return q.MemoryStreamManager.PendingInputStopped(ctx, session, message)
}

func (q *pendingHandoffQueue) GetEvents(ctx context.Context, session, message string,
	offset int,
) ([]interfaces.StreamEvent, int, error) {
	q.stopReads++
	if q.mode == "stop_read_failure" || q.mode == "final_stop_unknown" && q.stopReads >= 4 {
		return nil, 0, errors.New("fixture stop observation unavailable")
	}
	return q.MemoryStreamManager.GetEvents(ctx, session, message, offset)
}

func (q *pendingHandoffQueue) GetSteerEvents(ctx context.Context, session, message string,
	offset int,
) ([]interfaces.StreamEvent, int, error) {
	q.compatibility++
	return q.MemoryStreamManager.GetSteerEvents(ctx, session, message, offset)
}

func (q *pendingHandoffQueue) UpdateSteerEventData(ctx context.Context, session, message, id string,
	data map[string]interface{},
) (bool, error) {
	q.marks++
	if q.mode == "consume_failure" {
		return false, errors.New("fixture separate consume flag failure")
	}
	return q.MemoryStreamManager.UpdateSteerEventData(ctx, session, message, id, data)
}

func (q *pendingHandoffQueue) ClaimPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	won, err := q.MemoryStreamManager.ClaimPendingInput(ctx, key, snapshot, backlog)
	if won && q.afterClaim != nil {
		q.afterClaim()
	}
	if q.mode == "claim_unknown" && won {
		return false, errors.New("fixture claim acknowledgement unknown")
	}
	return won, err
}

func (q *pendingHandoffQueue) PreparePendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string, snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	won, err := q.MemoryStreamManager.PreparePendingInput(ctx, key, token, snapshot, backlog)
	if won && q.afterClaim != nil {
		q.afterClaim()
	}
	if q.mode == "claim_unknown" && won {
		return false, errors.New("fixture claim acknowledgement unknown")
	}
	return won, err
}

func TestPendingInputUsesRealQATeardownAndAuthorizedSingleHandoff(t *testing.T) {
	for _, mode := range []string{
		"pending", "user_stop", "unknown_cancel", "forged_data", "revoked", "revoked_after_claim",
		"stop_read_failure", "final_stop_unknown", "bad_record", "pair_unknown", "claim_unknown", "consume_failure",
		"denied", "pending_then_denied",
		"old_source", "old_request",
		"unsupported",
	} {
		t.Run(mode, func(t *testing.T) {
			h, root, s, messages, _, user, refs := scopedStreamFixture(t)
			store := &pendingHandoffMessages{streamProofMessages: messages, created: &steerPersistingMessageStub{}}
			store.unknown = mode == "pair_unknown"
			queue := &pendingHandoffQueue{MemoryStreamManager: stream.NewMemoryStreamManager(), mode: mode}
			if mode == "revoked_after_claim" {
				queue.afterClaim = func() { user.IsActive = false }
			}
			h.messageService, h.streamManager = store, queue
			s.asyncCtx, s.cancel = context.WithCancel(root)
			defer s.cancel()
			s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
			bus := event.NewEventBus()
			producer := &scopedProofStreamManager{StreamManager: queue, handler: h, stream: s, tenant: 1}
			s.streamHandler = NewAgentStreamHandler(s.asyncCtx, "s", "m", "r", 1,
				s.assistantMessage.CreatedAt, s.assistantMessage, producer, bus, nil, nil, nil)
			s.streamHandler.streamContext = s
			s.streamHandler.Subscribe()
			h.setupStopEventHandler(bus, "s", 1, s.assistantMessage, s.stopByUser)
			s.steerSink = newSteerSink(s.asyncCtx, "s", "r", s.assistantMessage, store, queue)
			require.NoError(t, queue.SetLiveRun(root, "s", "m", "r"))
			require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
				steerEventWithDelivery("first", "new explicit task", steerDeliveryInject),
				steerEventWithDelivery("second", "remaining instruction", steerDeliveryAfter),
			}))
			failureCtx := root
			if mode != "unknown_cancel" && mode != "forged_data" {
				failureCtx = event.WithPendingInputFailure(root)
			}
			code := "execution_error"
			if mode == "denied" {
				code = "access_denied"
				failureCtx = event.WithPendingInputDenial(failureCtx)
			}
			require.NoError(t, bus.Emit(failureCtx, event.Event{
				Type: event.EventError, Data: event.ErrorData{
					Stage: "agent_execution", ErrorCode: code,
					Error: "fixture execution stopped", Extra: map[string]interface{}{"pending_input": true},
				},
			}))
			if mode == "pending_then_denied" {
				require.NoError(t, bus.Emit(event.WithPendingInputDenial(root), event.Event{
					Type: event.EventError, Data: event.ErrorData{
						Stage: "agent_execution", ErrorCode: "access_denied",
						Error: "fixture denial after control failure",
					},
				}))
				require.True(t, s.pendingInputDenied.Load(),
					"duplicate terminal suppression cannot hide a real denial")
			}
			require.Error(t, s.asyncCtx.Err(), "the real scoped failure producer canceled the old async context")
			if mode == "user_stop" {
				require.NoError(t, bus.Emit(root, event.Event{
					Type: event.EventStop,
					Data: event.StopData{SessionID: "s", MessageID: "m", Reason: "user_requested"},
				}))
			}
			if mode == "revoked" {
				user.IsActive = false
			}
			if mode == "bad_record" {
				require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{{
					ID: "broken", Type: types.ResponseTypeSteer, Data: map[string]interface{}{"bad": make(chan int)},
				}}))
			}
			if mode == "old_source" {
				require.NoError(t, queue.ClaimLiveRun(root, "s", "new-m", "new-r"))
			}
			if mode == "old_request" {
				require.NoError(t, queue.ClaimLiveRun(root, "s", "m", "new-r"))
			}
			if mode == "unsupported" {
				h.streamManager = &snapshotLegacyReader{StreamManager: queue}
			}
			previous := &qaRequestContext{
				ctx: root, sessionID: "s", requestID: "r",
				session: &types.Session{ID: "s", TenantID: 1}, assistantMessage: s.assistantMessage,
				knowledgeScope: s.assistantMessage.ExecutionContext.KnowledgeScope.Clone(),
			}
			queue.stopReads = 0
			follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
			compatibilityReads := queue.compatibility
			old, _, err := queue.MemoryStreamManager.GetSteerEvents(root, "s", "m", 0)
			require.NoError(t, err)
			if mode == "bad_record" {
				require.Len(t, old, 3)
			} else {
				require.Len(t, old, 2)
			}
			if mode == "pending" || mode == "consume_failure" {
				require.NotNil(t, follow)
				defer follow.pendingHandoffCancel()
				require.Equal(t, "new explicit task", follow.query)
				require.True(t, follow.knowledgeScopeAdmitted)
				grant, err := access.WebWorkspaceAccessFromContext(follow.ctx)
				require.NoError(t, err)
				require.NoError(t, grant.Revalidate(follow.ctx))
				require.False(t, follow.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified)
				require.Empty(t, follow.assistantMessage.ExecutionContext.KnowledgeEvidence)
				live, run, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live, "preparation does not advertise an unstarted model")
				require.Equal(t, "r", run)
				state, err := queue.LookupPendingInput(root, "s")
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Equal(t, "prepared", state.Phase)
				require.False(t, state.Issued)
				_, target, targetRun := state.Key.IDs()
				require.Equal(t, follow.assistantMessage.ID, target)
				require.Equal(t, follow.requestID, targetRun)
				next, _, err := queue.MemoryStreamManager.GetSteerEvents(root, "s", target, 0)
				require.NoError(t, err)
				require.Empty(t, next, "no instruction is moved before a definite startup issuance")
				require.Equal(t, 2, store.created.n, "one new user row and one new assistant row")
				require.Nil(t, h.finishAgentQATurn(context.WithoutCancel(root), previous, s))
				require.Equal(t, 2, store.created.n, "duplicate teardown cannot create another task")
				s.stopByUser()
				require.ErrorIs(t, follow.ctx.Err(), context.Canceled,
					"an explicit stop on the original source also cancels the admitted successor")
			} else {
				require.Nil(t, follow)
				if mode == "pair_unknown" || mode == "final_stop_unknown" {
					require.Equal(t, 2, store.created.n)
				} else {
					require.Zero(t, store.created.n)
				}
			}
			for _, row := range old {
				wantConsumed := mode == "user_stop"
				require.Equal(t, wantConsumed, steerEventConsumed(row))
			}
			if mode != "user_stop" {
				require.Zero(t, compatibilityReads, "pending-input handoff never falls back to the lenient reader")
				require.Zero(t, queue.marks,
					"preparation cannot separately consume or duplicate a pending task")
			}
			if mode == "claim_unknown" || mode == "final_stop_unknown" || mode == "revoked_after_claim" {
				live, _, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live, "failed preparation retains its inspectable original source")
				state, err := queue.LookupPendingInput(root, "s")
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Equal(t, "failed", state.Phase)
				require.False(t, state.Issued)
				require.Nil(t, h.finishAgentQATurn(context.WithoutCancel(root), previous, s))
				wantRows := 0
				if mode == "final_stop_unknown" {
					wantRows = 2
				}
				require.Equal(t, wantRows, store.created.n, "reconciliation cannot resend or create another pair")
			}
			if mode == "old_source" || mode == "old_request" {
				live, run, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, "new-r", run, "old teardown cannot clear a rebound marker's request ID")
				if mode == "old_source" {
					require.Equal(t, "new-m", live)
				} else {
					require.Equal(t, "m", live)
				}
			}
			require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
			require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
		})
	}
}

func TestPendingInputSuccessorSSECloneRetainsOnlyTrustedSourceStop(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary_clone", true: "pending_handoff"}[trusted], func(t *testing.T) {
			parent, stop := context.WithCancel(t.Context())
			defer stop()
			req := &qaRequestContext{ctx: parent}
			if trusted {
				req.pendingHandoffCancel = stop
			}
			base := context.WithValue(parent, types.LanguageContextKey, "cloned values")
			async, cancel := context.WithCancel(pendingInputAsyncParent(base, req))
			defer cancel()
			stop()
			require.Equal(t, "cloned values", async.Value(types.LanguageContextKey))
			if trusted {
				require.ErrorIs(t, async.Err(), context.Canceled)
			} else {
				require.NoError(t, async.Err(), "ordinary SSE retains its existing connection-independent semantics")
			}
		})
	}
}
