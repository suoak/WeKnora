package session

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type renewedAuthorityUsers struct {
	access.WebUserLookup
	reads  atomic.Int64
	denied atomic.Int64
}

type renewedAuthorityMessages struct {
	ordinaryProgressMessages
	unsealedFinalizes atomic.Int64
}

func (m *renewedAuthorityMessages) FinalizeMessageFailure(ctx context.Context,
	session, message, request string, payload []byte,
) error {
	m.mu.Lock()
	sealed := m.row.IsCompleted && !m.row.ExecutionContext.KnowledgeEvidenceVerified &&
		len(m.row.ExecutionContext.KnowledgeEvidence) == 0
	m.mu.Unlock()
	if !sealed {
		m.unsealedFinalizes.Add(1)
		return access.ErrForbidden
	}
	return m.streamProofMessages.FinalizeMessageFailure(ctx, session, message, request, payload)
}

func (u *renewedAuthorityUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	u.reads.Add(1)
	row, err := u.WebUserLookup.GetUserByID(ctx, id)
	if err == nil && row != nil && !row.IsActive {
		u.denied.Add(1)
	}
	return row, err
}

func TestOrdinaryRenewedWindowReachesRevocationAndParentCancellation(t *testing.T) {
	for _, mode := range []string{"saved", "revoked", "parent_cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, _, user, refs := scopedStreamFixture(t)
				users := &renewedAuthorityUsers{WebUserLookup: h.webWorkspaceAccess.Users}
				h.webWorkspaceAccess.Users = users
				storeMessages := &renewedAuthorityMessages{ordinaryProgressMessages: ordinaryProgressMessages{messages}}
				h.messageService = storeMessages
				parent, cancel := context.WithCancel(root)
				defer cancel()
				s.asyncCtx = parent
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				store := stream.NewMemoryStreamManager()
				producer := &scopedProofStreamManager{StreamManager: store, handler: h, stream: s, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{},
					s.assistantMessage, producer, bus, nil, nil, nil)
				handler.streamContext, s.streamHandler = s, handler
				handler.Subscribe()
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(phase)
				body := func(text string) error {
					return bus.Emit(phase, event.Event{
						ID: "same-answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
						Data: event.AgentFinalAnswerData{Content: text},
					})
				}
				for _, at := range []time.Duration{134 * time.Second, 170 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					candidate := time.Now()
					require.NoError(t, body("verified body. "))
					require.NoError(t, window.AuthorizedBody(candidate))
				}
				time.Sleep(time.Until(start.Add(200 * time.Second)))
				require.NoError(t, phase.Err(), "the renewed window must survive the old 194s bound")
				require.NoError(t, parent.Err())
				require.NoError(t, window.Check())
				require.EqualValues(t, 30000,
					window.DiagnosticFields(time.Now())["answer_window_remaining_ms"])
				reads := users.reads.Load()
				require.Positive(t, reads)
				require.Zero(t, users.denied.Load())
				switch mode {
				case "revoked":
					user.IsActive = false
				case "parent_cancel":
					cancel()
					require.ErrorIs(t, context.Cause(parent), context.Canceled)
					require.ErrorIs(t, context.Cause(phase), context.Canceled)
				}
				candidate := time.Now()
				err := body("third body. ")
				if mode != "saved" {
					var terminal *types.MessageExecutionTerminal
					if mode == "revoked" {
						require.ErrorIs(t, err, access.ErrForbidden)
						require.Greater(t, users.reads.Load(), reads)
						require.Positive(t, users.denied.Load(), "the real live user read observed revocation")
						require.NoError(t, parent.Err())
					} else {
						require.ErrorIs(t, err, context.Canceled)
						require.Equal(t, reads, users.reads.Load(),
							"parent checkpoint stops before fresh authority I/O")
						terminal = &types.MessageExecutionTerminal{
							State: types.MessageExecutionTerminalStateFailed, Code: "cancelled",
							Stage: "agent_execution", StopReason: "parent_cancelled", DeadlineOrigin: "parent",
						}
					}
					require.NoError(t, bus.Emit(context.WithoutCancel(parent), event.Event{
						Type: event.EventAgentComplete,
						Data: event.AgentCompleteData{MessageID: "m", Failure: terminal},
					}))
					// Execute emits completion from executeLoop's defer, then its
					// outer error event. Only that real error channel seals a
					// parent-checkpoint failure before the narrow finalizer runs.
					failure := s.getFailureTerminal()
					require.NotNil(t, failure)
					require.NoError(t, bus.Emit(parent, event.Event{
						Type: event.EventError,
						Data: event.ErrorData{
							Stage: "agent_execution", ErrorCode: failure.Code, Error: "fixture execution failed",
							StopReason: failure.StopReason, DeadlineOrigin: failure.DeadlineOrigin,
						},
					}))
					require.True(t, s.proofSealed)
					require.Positive(t, messages.clears)
					require.Zero(t, messages.finalizeCalls, "error publication seals before persistence")
					require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					h.completeStreamAssistantMessage(root, s, "", "")
					require.Zero(t, storeMessages.unsealedFinalizes.Load())
					require.Equal(t, 1, messages.finalizeCalls)
					require.Zero(t, messages.messageUpdates, "failure cannot use successful persistence")
					require.Empty(t, messages.row.Content)
					require.Empty(t, messages.row.KnowledgeReferences)
					require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					require.NotNil(t, messages.row.ExecutionContext.ExecutionTerminal)
					frames, _, readErr := store.GetEvents(root, "s", "m", 0)
					require.NoError(t, readErr)
					bodies := 0
					for _, frame := range frames {
						require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
						if frame.Type == types.ResponseTypeAnswer {
							bodies++
							require.False(t, frame.Done)
							require.NotContains(t, frame.Content, "third body")
						}
					}
					require.Equal(t, 2, bodies)
					return
				}
				require.NoError(t, err)
				require.NoError(t, window.AuthorizedBody(candidate))
				require.Greater(t, users.reads.Load(), reads)
				time.Sleep(30 * time.Second)
				require.NoError(t, bus.Emit(phase, event.Event{
					Type: event.EventAgentReferences,
					Data: event.AgentReferencesData{References: []*types.SearchResult(refs)},
				}))
				require.NoError(t, bus.Emit(event.AnswerCommitted(phase), event.Event{
					ID: "same-answer", Type: event.EventAgentFinalAnswer,
					Data: event.AgentFinalAnswerData{Done: true},
				}))
				require.NoError(t, bus.Emit(root, event.Event{
					Type: event.EventAgentComplete,
					Data: event.AgentCompleteData{
						MessageID: "m", FinalAnswer: "verified body. verified body. third body. ",
					},
				}))
				h.completeStreamAssistantMessage(root, s, "", "")
				stored, err := h.streamAuthMessage(root, "s", "m")
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.True(t, stored.IsCompleted)
				require.Equal(t, "verified body. verified body. third body. ", stored.Content)
				require.Equal(t, refs, stored.KnowledgeReferences)
				require.True(t, stored.ExecutionContext.KnowledgeEvidenceVerified)
				require.NoError(t, h.authorizeStreamMessage(root, stored))
				frames, _, err := store.GetEvents(root, "s", "m", 0)
				require.NoError(t, err)
				bodies, references, done := 0, 0, 0
				for _, frame := range frames {
					if frame.Type == types.ResponseTypeAnswer {
						require.Equal(t, "same-answer", frame.ID)
						if frame.Done {
							done++
						} else {
							bodies++
						}
					}
					if frame.Type == types.ResponseTypeReferences {
						references++
					}
				}
				require.Equal(t, 3, bodies)
				require.Equal(t, 1, references)
				require.Equal(t, 1, done)
			})
		})
	}
}
