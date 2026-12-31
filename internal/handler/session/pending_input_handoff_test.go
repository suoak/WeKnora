package session

import (
	"context"
	"testing"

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

func TestPendingInputUsesRealQATeardownAndAuthorizedSingleHandoff(t *testing.T) {
	for _, mode := range []string{"pending", "user_stop", "unknown_cancel", "forged_data", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			h, root, s, messages, _, user, refs := scopedStreamFixture(t)
			store := &pendingHandoffMessages{streamProofMessages: messages, created: &steerPersistingMessageStub{}}
			queue := stream.NewMemoryStreamManager()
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
			if mode == "pending" || mode == "user_stop" || mode == "revoked" {
				failureCtx = event.WithPendingInputFailure(root)
			}
			require.NoError(t, bus.Emit(failureCtx, event.Event{
				Type: event.EventError, Data: event.ErrorData{
					Stage: "agent_execution", ErrorCode: "execution_error",
					Error: "fixture execution stopped", Extra: map[string]interface{}{"pending_input": true},
				},
			}))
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
			previous := &qaRequestContext{
				ctx: root, sessionID: "s", requestID: "r",
				session: &types.Session{ID: "s", TenantID: 1}, assistantMessage: s.assistantMessage,
				knowledgeScope: s.assistantMessage.ExecutionContext.KnowledgeScope.Clone(),
			}
			follow := h.finishAgentQATurn(context.WithoutCancel(root), previous, s)
			old, _, err := queue.GetSteerEvents(root, "s", "m", 0)
			require.NoError(t, err)
			require.Len(t, old, 2)
			if mode == "pending" {
				require.NotNil(t, follow)
				require.Equal(t, "new explicit task", follow.query)
				require.True(t, follow.knowledgeScopeAdmitted)
				grant, err := access.WebWorkspaceAccessFromContext(follow.ctx)
				require.NoError(t, err)
				require.NoError(t, grant.Revalidate(follow.ctx))
				require.False(t, follow.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified)
				require.Empty(t, follow.assistantMessage.ExecutionContext.KnowledgeEvidence)
				live, _, err := queue.GetLiveRun(root, "s")
				require.NoError(t, err)
				require.Equal(t, follow.assistantMessage.ID, live)
				next, _, err := queue.GetSteerEvents(root, "s", live, 0)
				require.NoError(t, err)
				require.Len(t, next, 1)
				require.Equal(t, "second", next[0].ID)
				require.Equal(t, 2, store.created.n, "one new user row and one new assistant row")
				require.Nil(t, h.finishAgentQATurn(context.WithoutCancel(root), previous, s))
				require.Equal(t, 2, store.created.n, "duplicate teardown cannot create another task")
			} else {
				require.Nil(t, follow)
				require.Zero(t, store.created.n)
			}
			for _, row := range old {
				wantConsumed := mode == "pending" || mode == "user_stop"
				require.Equal(t, wantConsumed, steerEventConsumed(row))
			}
			require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
			require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
		})
	}
}
