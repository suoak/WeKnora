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
	"gorm.io/gorm"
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
	mode        string
	pairCalls   atomic.Int64
	sqlFault    atomic.Bool
	indexCalls  atomic.Int64
	indexTenant atomic.Uint64
}

func (m *pendingLifecycleMessages) IndexMessageToKB(ctx context.Context, _, _, _, _ string) {
	if tenant, ok := types.TenantInfoFromContext(ctx); ok && tenant != nil {
		m.indexTenant.Store(tenant.ID)
	}
	m.indexCalls.Add(1)
}

type pendingLifecycleTenants struct {
	interfaces.TenantService
}

func (s *pendingLifecycleTenants) GetTenantByID(ctx context.Context, id uint64) (*types.Tenant, error) {
	rows, err := s.TenantService.GetTenantsByIDs(ctx, []uint64{id})
	if err != nil {
		return nil, err
	}
	if row := rows[id]; row != nil {
		return row, nil
	}
	return nil, access.ErrForbidden
}

func (m *pendingLifecycleMessages) PersistPendingInputPair(ctx context.Context, key interfaces.PendingInputKey,
	u, a *types.Message,
) (*types.Message, *types.Message, error) {
	m.pairCalls.Add(1)
	if m.mode == "sql_failure" {
		m.sqlFault.Store(true)
		return nil, nil, errors.New("fixture SQL failure before either insert")
	}
	savedUser, savedAssistant, err := m.pendingHandoffMessages.PersistPendingInputPair(ctx, key, u, a)
	if m.mode == "sql_unknown" && err != nil {
		m.sqlFault.Store(true)
	}
	return savedUser, savedAssistant, err
}

func (m *pendingLifecycleMessages) GetMessage(ctx context.Context, session, id string) (*types.Message, error) {
	return m.GetMessageStreamAuth(ctx, session, id)
}

func (m *pendingLifecycleMessages) UpdateMessage(ctx context.Context, row *types.Message) error {
	if row.ID == m.row.ID {
		return m.streamProofMessages.UpdateMessage(ctx, row)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := m.created.byID[row.ID]
	if stored == nil || stored.SessionID != row.SessionID || stored.RequestID != row.RequestID {
		return access.ErrForbidden
	}
	if stored.ExecutionContext.KnowledgeScope != nil && stored.IsCompleted {
		return access.ErrForbidden // Match the repository's scoped late-writer seal.
	}
	detached := *row
	m.created.byID[row.ID] = &detached
	return nil
}

func (m *pendingLifecycleMessages) GetMessageStreamAuth(ctx context.Context,
	session, id string,
) (*types.Message, error) {
	if id == m.row.ID {
		return m.streamProofMessages.GetMessageStreamAuth(ctx, session, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.created.byID[id]
	if row == nil {
		return nil, gorm.ErrRecordNotFound
	}
	if row.SessionID != session {
		return nil, access.ErrForbidden
	}
	copyRow := *row
	return &copyRow, nil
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
	if row.IsCompleted {
		return nil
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
		if existing := m.row.ExecutionContext.ExecutionTerminal; existing != nil {
			if existing.State == types.MessageExecutionTerminalStateFailed && existing.RequestID == request {
				return nil
			}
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
	mode             string
	afterClaim       func()
	claims           atomic.Int64
	commits          atomic.Int64
	fault            atomic.Bool
	starts           atomic.Int64
	startCommits     atomic.Int64
	terminalFailures atomic.Int64
	beforeStart      chan struct{}
	allowStart       chan struct{}
}

func (q *pendingLifecycleQueue) AppendEvent(ctx context.Context, session, message string,
	row interfaces.StreamEvent,
) error {
	if q.mode == "terminal_write_failure" && row.Done &&
		(row.Type == types.ResponseTypeError || row.Type == types.ResponseTypeComplete) {
		q.terminalFailures.Add(1)
		return errors.New("fixture terminal append failed")
	}
	return q.MemoryStreamManager.AppendEvent(ctx, session, message, row)
}

func (q *pendingLifecycleQueue) ClaimPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	q.claims.Add(1)
	if q.mode == "cas_failure" {
		q.fault.Store(true)
		return false, errors.New("fixture CAS failed without committing")
	}
	won, err := q.MemoryStreamManager.ClaimPendingInput(ctx, key, snapshot, backlog)
	if won {
		q.commits.Add(1)
	}
	if won && q.afterClaim != nil {
		q.afterClaim()
	}
	if q.mode == "cas_unknown" && won {
		q.fault.Store(true)
		return false, errors.New("fixture CAS acknowledgement lost after commit")
	}
	return won, err
}

func (q *pendingLifecycleQueue) PreparePendingInput(ctx context.Context, key interfaces.PendingInputKey, token string,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	q.claims.Add(1)
	if q.mode == "cas_failure" {
		q.fault.Store(true)
		return false, errors.New("fixture prepare failed")
	}
	backend, ok := any(q.MemoryStreamManager).(interface {
		PreparePendingInput(context.Context, interfaces.PendingInputKey, string,
			[]interfaces.StreamEvent, []interfaces.StreamEvent) (bool, error)
	})
	if !ok {
		return false, errors.New("prepare capability absent on comparison head")
	}
	won, err := backend.PreparePendingInput(ctx, key, token, snapshot, backlog)
	if won {
		q.commits.Add(1)
		if q.afterClaim != nil {
			q.afterClaim()
		}
	}
	if q.mode == "cas_unknown" && won {
		q.fault.Store(true)
		return false, errors.New("fixture prepare acknowledgement lost")
	}
	return won, err
}

func (q *pendingLifecycleQueue) StartPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	q.starts.Add(1)
	if q.beforeStart != nil {
		close(q.beforeStart)
		select {
		case <-q.allowStart:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	backend, ok := any(q.MemoryStreamManager).(interface {
		StartPendingInput(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	if !ok {
		return false, errors.New("startup capability absent on comparison head")
	}
	won, err := backend.StartPendingInput(ctx, key, token)
	if won {
		q.startCommits.Add(1)
	}
	if q.mode == "startup_unknown" && won {
		q.fault.Store(true)
		return false, errors.New("fixture startup acknowledgement lost")
	}
	return won, err
}

func pendingLifecycleFixture(t *testing.T, mode string) (*Handler, context.Context,
	*qaRequestContext, *sseStreamContext, *pendingLifecycleMessages, *pendingLifecycleQueue, *pendingLifecycleSession,
) {
	t.Helper()
	h, root, s, messages, _, _, _ := scopedStreamFixture(t)
	h.tenantService = &pendingLifecycleTenants{TenantService: h.tenantService}
	store := &pendingLifecycleMessages{pendingHandoffMessages: &pendingHandoffMessages{
		streamProofMessages: messages, created: &steerPersistingMessageStub{}, unknown: mode == "sql_unknown",
	}, mode: mode}
	queue := &pendingLifecycleQueue{MemoryStreamManager: stream.NewMemoryStreamManager(), mode: mode}
	if mode == "revoked_after_exchange" {
		queue.afterClaim = func() {
			queue.fault.Store(true)
			for _, member := range h.webWorkspaceAccess.Members.(*webScopeMembers).rows {
				if member.UserID == "user-a" && member.TenantID == 2 {
					member.Status = types.TenantMemberStatusSuspended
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
			follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
			if follow != nil {
				defer follow.pendingHandoffCancel()
			}
			key := interfaces.PendingInputKey{
				TenantID: 1, OwnerID: "user-a", SessionID: "s",
				SourceMessage: "m", SourceRun: "r", EventID: "first",
			}
			u, a, requestID := key.IDs()
			var reread []*types.Message
			for _, id := range []string{u, a} {
				row, err := store.GetMessage(root, "s", id)
				if err == nil && row != nil {
					reread = append(reread, row)
				}
			}
			source, sourceErr := queue.ReadSteerEventsStrict(root, "s", "m")
			response := pendingLifecycleHTTP(root, t, h, http.MethodGet, "/sessions/s/steer", "")
			var body struct {
				Items []struct {
					ID string `json:"steer_id"`
				} `json:"items"`
			}
			decodeErr := json.Unmarshal(response.Body.Bytes(), &body)
			ids := make([]string, 0, len(body.Items))
			for _, item := range body.Items {
				ids = append(ids, item.ID)
			}
			// Record every boundary before any assertion can stop this case.
			t.Logf("mode=%s follow=%t SQL_attempts=%d SQL_rows=%d stable_rereads=%d "+
				"CAS_attempts=%d CAS_commits=%d queue_fault=%t SQL_fault=%t source_rows=%d "+
				"source_read_failed=%t GET_status=%d GET_ids=%v QA_entries=%d",
				mode, follow != nil, store.pairCalls.Load(), store.created.n, len(reread),
				queue.claims.Load(), queue.commits.Load(), queue.fault.Load(), store.sqlFault.Load(), len(source),
				sourceErr != nil, response.Code, ids, session.calls.Load())
			require.Nil(t, follow)
			require.Equal(t, int64(1), queue.claims.Load())
			wantCommit := int64(1)
			if mode == "cas_failure" {
				wantCommit = 0
			}
			require.Equal(t, wantCommit, queue.commits.Load())
			wantPairs := int64(0)
			if mode == "sql_failure" || mode == "sql_unknown" {
				wantPairs = 1
			}
			require.Equal(t, wantPairs, store.pairCalls.Load())
			if mode == "sql_failure" || mode == "sql_unknown" {
				require.True(t, store.sqlFault.Load())
			} else {
				require.True(t, queue.fault.Load())
			}
			require.NoError(t, sourceErr)
			require.Len(t, source, 2, "the source is retained for reconciliation")
			require.NoError(t, decodeErr)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, []string{"first", "second"}, ids, "exact visible tasks; first is never hidden as consumed")
			require.Zero(t, session.calls.Load())
			if mode == "sql_unknown" {
				require.Equal(t, 2, store.created.n)
				require.Len(t, reread, 2, "both stable persisted rows must actually be read back")
				require.Equal(t, []string{u, a}, []string{reread[0].ID, reread[1].ID})
				for _, row := range reread {
					require.Equal(t, requestID, row.RequestID)
				}
				row := reread[1]
				require.True(t, row.IsCompleted, "never-started history must be an explicit failure, not a live ghost")
				require.NotNil(t, row.ExecutionContext.ExecutionTerminal)
				require.False(t, row.ExecutionContext.KnowledgeEvidenceVerified)
			} else {
				require.Zero(t, store.created.n)
				require.Empty(t, reread)
			}
		})
	}
}

func TestPendingInputCustomAgentQAPositiveAndHTTPStops(t *testing.T) {
	for _, mode := range []string{
		"no_stop", "terminal_write_failure", "stop_source_after_entry", "stop_target_after_entry",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, previous, s, _, queue, session := pendingLifecycleFixture(t, mode)
				follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
				require.NotNil(t, follow)
				defer follow.pendingHandoffCancel()
				stopping := mode == "stop_source_after_entry" || mode == "stop_target_after_entry"
				session.waitForStop = stopping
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
				if stopping {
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
					select {
					case <-session.finished:
					case <-time.After(2 * time.Second):
					}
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
				if mode == "terminal_write_failure" {
					require.Positive(t, queue.terminalFailures.Load(), "the missing terminal was actually attempted")
					frames, _, err := queue.GetEvents(root, "s", follow.assistantMessage.ID, 0)
					require.NoError(t, err)
					for _, frame := range frames {
						terminal := frame.Done && (frame.Type == types.ResponseTypeError ||
							frame.Type == types.ResponseTypeComplete)
						require.False(t, terminal, "watcher exit cannot depend on an absent terminal")
					}
				}
				select {
				case <-follow.ctx.Done():
				case <-time.After(2 * time.Second):
					follow.pendingHandoffCancel()
					t.Fatal("the trusted QA invocation did not release its lifetime")
				}
				synctest.Wait()
				require.NotNil(t, follow.streamCtx)
				select {
				case <-follow.streamCtx.stopWatcherDone:
				default:
					t.Fatal("completed or failed trusted QA left its stop watcher running")
				}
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

func TestPendingInputHTTPStopAtStartupGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, s, _, queue, session := pendingLifecycleFixture(t, "stop_at_gate")
		follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		queue.beforeStart, queue.allowStart = make(chan struct{}), make(chan struct{})
		session.waitForStop = true
		h.startSteerFollowUp(root, follow)
		synctest.Wait()
		gateReached := false
		select {
		case <-queue.beforeStart:
			gateReached = true
		default:
		}
		response := pendingLifecycleHTTP(root, t, h, http.MethodPost, "/sessions/s/stop", `{"message_id":"m"}`)
		close(queue.allowStart)
		synctest.Wait()
		follow.pendingHandoffCancel()
		synctest.Wait()
		t.Logf("gate_reached=%t start_attempts=%d start_commits=%d QA_entries=%d stop_status=%d",
			gateReached, queue.starts.Load(), queue.startCommits.Load(), session.calls.Load(), response.Code)
		require.True(t, gateReached, "the real startup reaches its final arbitration after setup/authorization")
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, int64(1), queue.starts.Load())
		require.Zero(t, queue.startCommits.Load())
		require.Zero(t, session.calls.Load(), "the acknowledged stop wins before issuance")
	})
}

func TestPendingInputStartupUnknownNeverReplaysAndRemainsVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, previous, s, store, queue, session := pendingLifecycleFixture(t, "startup_unknown")
		follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
		require.NotNil(t, follow)
		defer follow.pendingHandoffCancel()
		h.startSteerFollowUp(root, follow)
		select {
		case <-follow.ctx.Done():
		case <-time.After(2 * time.Second):
		}
		synctest.Wait()
		response := pendingLifecycleHTTP(root, t, h, http.MethodGet, "/sessions/s/steer", "")
		var body struct {
			Items []struct {
				ID string `json:"steer_id"`
			} `json:"items"`
		}
		decodeErr := json.Unmarshal(response.Body.Bytes(), &body)
		ids := make([]string, 0, len(body.Items))
		for _, item := range body.Items {
			ids = append(ids, item.ID)
		}
		row, readErr := store.GetMessage(root, "s", follow.assistantMessage.ID)
		t.Logf("start_attempts=%d start_commits=%d unknown=%t QA_entries=%d GET_status=%d GET_ids=%v row_read=%t",
			queue.starts.Load(), queue.startCommits.Load(), queue.fault.Load(), session.calls.Load(),
			response.Code, ids, readErr == nil)
		require.Equal(t, int64(1), queue.starts.Load())
		require.Equal(t, int64(1), queue.startCommits.Load())
		require.True(t, queue.fault.Load())
		require.Zero(t, session.calls.Load(), "lost acknowledgement never permits a speculative QA call")
		require.NoError(t, decodeErr)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, []string{"first", "second"}, ids)
		require.NoError(t, readErr)
		require.NotNil(t, row)
		require.True(t, row.IsCompleted)
		require.NotNil(t, row.ExecutionContext.ExecutionTerminal)
		require.Nil(t, h.finishAgentQATurn(context.WithoutCancel(root), previous, s),
			"duplicate teardown cannot replay startup")
		require.Equal(t, int64(1), queue.startCommits.Load())
	})
}
