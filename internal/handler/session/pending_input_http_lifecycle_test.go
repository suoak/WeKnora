package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The HTTP and QA handlers are real. Only the owned-session service, persistence
// and AgentQA boundary are fixtures; these counts are not provider/HTTP calls.
type pendingLifecycleSession struct {
	interfaces.SessionService
	row         *types.Session
	calls       atomic.Int64
	entered     chan context.Context
	finished    chan struct{}
	waitForStop bool
}

func (s *pendingLifecycleSession) GetOwnedSession(ctx context.Context, id string) (*types.Session, error) {
	if id != s.row.ID || types.SessionOwnerIDFromContext(ctx) != s.row.UserID {
		return nil, access.ErrForbidden
	}
	return s.row, nil
}

func (*pendingLifecycleSession) UpdateSessionLastRequestState(context.Context, string,
	*types.SessionLastRequestState,
) error {
	return nil
}

func (s *pendingLifecycleSession) AgentQA(ctx context.Context, _ *types.QARequest, _ *event.EventBus) error {
	s.calls.Add(1)
	defer close(s.finished)
	s.entered <- ctx
	if s.waitForStop {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("fixture AgentQA boundary entered")
}

type pendingLifecycleAgents struct {
	interfaces.CustomAgentService
	row *types.CustomAgent
}

func (a *pendingLifecycleAgents) GetAgentByID(_ context.Context, id string) (*types.CustomAgent, error) {
	if id != a.row.ID {
		return nil, access.ErrForbidden
	}
	return a.row, nil
}

type pendingLifecycleMessages struct {
	*pendingHandoffMessages
	mode      string
	pairCalls atomic.Int64
}

func (m *pendingLifecycleMessages) PersistPendingInputPair(ctx context.Context, key interfaces.PendingInputKey,
	u, a *types.Message,
) (*types.Message, *types.Message, error) {
	m.pairCalls.Add(1)
	if m.mode == "sql_failure" {
		return nil, nil, errors.New("fixture SQL failure before either insert")
	}
	return m.pendingHandoffMessages.PersistPendingInputPair(ctx, key, u, a)
}

func (m *pendingLifecycleMessages) GetMessage(ctx context.Context, session, id string) (*types.Message, error) {
	return m.GetMessageStreamAuth(ctx, session, id)
}

func (m *pendingLifecycleMessages) GetMessageStreamAuth(ctx context.Context,
	session, id string,
) (*types.Message, error) {
	if id == m.row.ID {
		return m.streamProofMessages.GetMessageStreamAuth(ctx, session, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.created.GetMessage(ctx, session, id)
}

func (m *pendingLifecycleMessages) ClearMessageEvidence(ctx context.Context, session, id string) error {
	if id == m.row.ID {
		return m.streamProofMessages.ClearMessageEvidence(ctx, session, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.created.byID[id]
	if row == nil {
		return access.ErrForbidden
	}
	row.IsCompleted = true
	row.ExecutionContext.KnowledgeEvidenceVerified, row.ExecutionContext.KnowledgeEvidence = false, nil
	return nil
}

func (m *pendingLifecycleMessages) FinalizeMessageFailure(ctx context.Context,
	session, id, request string, payload []byte,
) error {
	if id == m.row.ID {
		if !m.row.IsCompleted || m.row.ExecutionContext.KnowledgeEvidenceVerified {
			return access.ErrForbidden
		}
		return m.streamProofMessages.FinalizeMessageFailure(ctx, session, id, request, payload)
	}
	var terminal types.MessageExecutionTerminal
	if err := json.Unmarshal(payload, &terminal); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.created.byID[id]
	if row == nil || row.SessionID != session || row.RequestID != request {
		return access.ErrForbidden
	}
	if row.ExecutionContext.KnowledgeEvidenceVerified ||
		row.ExecutionContext.KnowledgeScope != nil && !row.IsCompleted {
		return access.ErrForbidden // Match the real repository: seal before finalizing a scoped failure.
	}
	if existing := row.ExecutionContext.ExecutionTerminal; existing != nil {
		if existing.RequestID == request && existing.State == types.MessageExecutionTerminalStateFailed {
			return nil
		}
		return access.ErrForbidden
	}
	terminal.RequestID = request
	row.IsCompleted = true
	row.Content, row.KnowledgeReferences = "", nil
	row.ExecutionContext.KnowledgeEvidenceVerified, row.ExecutionContext.KnowledgeEvidence = false, nil
	row.ExecutionContext.ExecutionTerminal = types.NormalizeMessageExecutionTerminal(&terminal)
	return nil
}

type pendingLifecycleQueue struct {
	*stream.MemoryStreamManager
	mode       string
	afterClaim func()
	claims     atomic.Int64
}

func (q *pendingLifecycleQueue) ClaimPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	q.claims.Add(1)
	if q.mode == "cas_failure" {
		return false, errors.New("fixture CAS failed without committing")
	}
	won, err := q.MemoryStreamManager.ClaimPendingInput(ctx, key, snapshot, backlog)
	if won && q.afterClaim != nil {
		q.afterClaim()
	}
	if q.mode == "cas_unknown" && won {
		return false, errors.New("fixture CAS acknowledgement lost after commit")
	}
	return won, err
}

func pendingLifecycleFixture(t *testing.T, mode string) (*Handler, context.Context,
	*qaRequestContext, *sseStreamContext, *pendingLifecycleMessages, *pendingLifecycleQueue, *pendingLifecycleSession,
) {
	t.Helper()
	h, root, s, messages, _, _, _ := scopedStreamFixture(t)
	store := &pendingLifecycleMessages{pendingHandoffMessages: &pendingHandoffMessages{
		streamProofMessages: messages, created: &steerPersistingMessageStub{}, unknown: mode == "sql_unknown",
	}, mode: mode}
	queue := &pendingLifecycleQueue{MemoryStreamManager: stream.NewMemoryStreamManager(), mode: mode}
	if mode == "revoked_after_exchange" {
		queue.afterClaim = func() {
			for _, member := range h.webWorkspaceAccess.Members.(*webScopeMembers).rows {
				if member.UserID == "user-a" && member.TenantID == 2 {
					member.Status = types.TenantMemberStatusInactive
				}
			}
		}
	}
	session := &pendingLifecycleSession{
		row:     &types.Session{ID: "s", TenantID: 1, UserID: "user-a"},
		entered: make(chan context.Context, 1), finished: make(chan struct{}),
	}
	h.messageService, h.streamManager, h.sessionService = store, queue, session
	agent := &types.CustomAgent{
		ID: "lifecycle-agent", TenantID: 1,
		Config: types.CustomAgentConfig{AgentMode: types.AgentModeSmartReasoning},
	}
	h.customAgentService = &pendingLifecycleAgents{row: agent}
	s.asyncCtx, s.cancel = context.WithCancel(root)
	t.Cleanup(s.cancel)
	s.cancel() // The original scoped producer already sealed the old stream.
	s.pendingInputFailure.Store(true)
	terminal := &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed,
		Code:  "execution_error", Stage: "agent_execution", RequestID: "r",
	}
	s.setFailureTerminal(terminal)
	messages.row.IsCompleted, s.assistantMessage.IsCompleted = true, true
	messages.row.ExecutionContext.ExecutionTerminal = terminal
	require.NoError(t, queue.SetLiveRun(root, "s", "m", "r"))
	first := steerEventWithDelivery("first", "first explicit task", steerDeliveryInject)
	first.Data["knowledge_scope"] = &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{2}, KnowledgeBaseIDs: []string{"kb-b1"},
	}
	require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{
		first,
		steerEventWithDelivery("second", "second explicit task", steerDeliveryAfter),
	}))
	previous := &qaRequestContext{
		ctx: root, sessionID: "s", requestID: "r", session: session.row,
		assistantMessage: s.assistantMessage, customAgent: agent,
		knowledgeScope: s.assistantMessage.ExecutionContext.KnowledgeScope.Clone(),
	}
	return h, root, previous, s, store, queue, session
}

func pendingLifecycleHTTP(root context.Context, t *testing.T, h *Handler,
	method, path, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		c.Set(types.TenantIDContextKey.String(), uint64(1))
		c.Next()
	})
	router.POST("/sessions/:session_id/stop", h.StopSession)
	router.GET("/sessions/:id/steer", h.ListSteerMessages)
	request := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(root)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestPendingInputHTTPStopSealedSourcePreventsQAHandoff(t *testing.T) {
	h, root, previous, s, store, queue, session := pendingLifecycleFixture(t, "stop")
	response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
	require.Equal(t, http.StatusOK, response.Code)
	follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
	if follow != nil {
		defer follow.pendingHandoffCancel()
	}
	require.Nil(t, follow, "the successful HTTP stop precedes any new startup permission")
	require.Zero(t, store.created.n)
	require.Zero(t, session.calls.Load())
	rows, err := queue.ReadSteerEventsStrict(root, "s", "m")
	require.NoError(t, err)
	for _, row := range rows {
		require.True(t, steerEventConsumed(row), "a confirmed stop explicitly discards the queued follow-up")
	}
}

func TestPendingInputUnknownHandoffRemainsHTTPVisibleWithoutGhostHistory(t *testing.T) {
	for _, mode := range []string{
		"sql_failure", "sql_unknown", "cas_failure", "cas_unknown", "revoked_after_exchange",
	} {
		t.Run(mode, func(t *testing.T) {
			h, root, previous, s, store, queue, session := pendingLifecycleFixture(t, mode)
			require.Nil(t, h.finishAgentQATurn(context.WithoutCancel(root), previous, s))
			key := interfaces.PendingInputKey{
				TenantID: 1, OwnerID: "user-a", SessionID: "s",
				SourceMessage: "m", SourceRun: "r", EventID: "first",
			}
			u, a, requestID := key.IDs()
			wantPairs := int64(0)
			if mode == "sql_failure" || mode == "sql_unknown" {
				wantPairs = 1
			}
			t.Logf("mode=%s pair_calls=%d queue_claims=%d stored_rows=%d qa_entries=%d",
				mode, store.pairCalls.Load(), queue.claims.Load(), store.created.n, session.calls.Load())
			require.Equal(t, int64(1), queue.claims.Load(), "the targeted queue boundary actually executed once")
			require.Equal(t, wantPairs, store.pairCalls.Load())
			if mode == "sql_unknown" {
				require.Equal(t, 2, store.created.n)
				for _, id := range []string{u, a} {
					row, err := store.GetMessage(root, "s", id)
					require.NoError(t, err)
					require.NotNil(t, row)
					require.Equal(t, id, row.ID)
					require.Equal(t, requestID, row.RequestID)
				}
			} else {
				require.Zero(t, store.created.n)
			}
			response := pendingLifecycleHTTP(root, t, h, http.MethodGet, "/sessions/s/steer", "")
			require.Equal(t, http.StatusOK, response.Code)
			var body struct {
				Items []struct {
					ID string `json:"steer_id"`
				} `json:"items"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			ids := make([]string, 0, len(body.Items))
			for _, item := range body.Items {
				ids = append(ids, item.ID)
			}
			require.Contains(t, ids, "first", "the unstarted first task is visible, never hidden as consumed")
			require.Contains(t, ids, "second")
			require.Zero(t, session.calls.Load(), "SQL/CAS/authorization uncertainty cannot auto-start QA")
			for _, row := range store.created.byID {
				if row.Role == "assistant" {
					require.True(t, row.IsCompleted, "a definitively unstarted draft cannot look like a generating run")
					require.NotNil(t, row.ExecutionContext.ExecutionTerminal)
					require.False(t, row.ExecutionContext.KnowledgeEvidenceVerified)
				}
			}
		})
	}
}

func TestPendingInputCustomAgentQAPositiveAndHTTPStops(t *testing.T) {
	for _, mode := range []string{"no_stop", "stop_source_after_entry", "stop_target_after_entry"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, previous, s, _, queue, session := pendingLifecycleFixture(t, mode)
				follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
				require.NotNil(t, follow)
				defer follow.pendingHandoffCancel()
				session.waitForStop = mode != "no_stop"
				h.startSteerFollowUp(root, follow)
				synctest.Wait()
				var qaCtx context.Context
				select {
				case qaCtx = <-session.entered:
				default:
				}
				if qaCtx == nil {
					follow.pendingHandoffCancel()
					synctest.Wait()
					t.Fatal("real custom-agent executeQA never reached AgentQA")
				}
				if mode != "no_stop" {
					id := "m"
					if mode == "stop_target_after_entry" {
						id = follow.assistantMessage.ID
					}
					response := pendingLifecycleHTTP(root, t, h, http.MethodPost,
						"/sessions/s/stop", `{"message_id":"`+id+`"}`)
					frames, _, err := queue.GetEvents(root, "s", follow.assistantMessage.ID, 0)
					require.NoError(t, err)
					stopFound := false
					for _, frame := range frames {
						stopFound = stopFound || frame.Type == types.ResponseType(event.EventStop)
					}
					// Always reclaim the real QA goroutine, including when the old
					// implementation loses a source-ID stop after its row was sealed.
					time.Sleep(200 * time.Millisecond)
					synctest.Wait()
					canceled := qaCtx.Err()
					follow.pendingHandoffCancel()
					synctest.Wait()
					require.Equal(t, http.StatusOK, response.Code)
					require.True(t, stopFound, "the stable target receives a distributed stop before acknowledgement")
					require.ErrorIs(t, canceled, context.Canceled)
				}
				select {
				case <-session.finished:
				default:
					follow.pendingHandoffCancel()
					synctest.Wait()
					t.Fatal("AgentQA completion was not observed")
				}
				require.Equal(t, int64(1), session.calls.Load(), "one logical QA entry, no provider behavior inferred")
			})
		})
	}
}

func TestPendingInputHTTPStopAfterPreparationPrecedesRealQAEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, s, _, _, session := pendingLifecycleFixture(t, "prepare")
		follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
		require.Equal(t, http.StatusOK, response.Code)
		h.startSteerFollowUp(root, follow)
		synctest.Wait()
		require.Zero(t, session.calls.Load(), "actual executeQA must not enter the service after the acknowledged stop")
	})
}
