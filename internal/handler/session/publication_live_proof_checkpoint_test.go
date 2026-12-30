package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type checkpointProofMessages struct {
	*streamProofMessages
	afterRead func(context.Context, int) error
}

func (m *checkpointProofMessages) GetMessageStreamAuth(
	ctx context.Context, session, message string,
) (*types.Message, error) {
	row, err := m.streamProofMessages.GetMessageStreamAuth(ctx, session, message)
	if err != nil {
		return nil, err
	}
	if err := m.afterRead(ctx, m.gets); err != nil {
		return nil, err
	}
	return row, nil
}

type checkpointProofUsers struct {
	*webScopeUsers
	reads      int
	beforeRead func(context.Context) error
}

func (u *checkpointProofUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	u.reads++
	if err := u.beforeRead(ctx); err != nil {
		return nil, err
	}
	return u.webScopeUsers.GetUserByID(ctx, id)
}

type checkpointProofEvents struct {
	*streamProofEvents
	sourceAttempts int
	sourceWrite    func(context.Context) error
}

func (s *checkpointProofEvents) AppendEvent(
	ctx context.Context, session, message string, frame interfaces.StreamEvent,
) error {
	if frame.Type == types.ResponseTypeAnswer {
		s.sourceAttempts++
		if err := s.sourceWrite(ctx); err != nil {
			return err
		}
	}
	return s.streamProofEvents.AppendEvent(ctx, session, message, frame)
}

func TestScopedStreamPreLiveProofPublicationCheckpoint(t *testing.T) {
	for _, mode := range []string{
		"expired_after_successful_read", "live_query_deadline", "live_revocation",
		"mixed_live_denial", "message_read_error", "parent_cancel", "uncertain_write",
	} {
		t.Run(mode, func(t *testing.T) {
			h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
			parent, cancel := context.WithCancel(root)
			defer cancel()
			stream.cancel = cancel
			phase := &publicationDeadlineGate{
				Context: parent, done: make(chan struct{}), deadline: time.Now().Add(time.Hour),
			}
			expire := func() {
				// Advance both the clock boundary and cancellation together on
				// the synchronous publication goroutine.
				phase.deadline = time.Now().Add(-time.Second)
				phase.expire()
			}
			h.messageService = &checkpointProofMessages{streamProofMessages: messages, afterRead: func(
				ctx context.Context, reads int,
			) error {
				if mode == "mixed_live_denial" && reads == 3 {
					require.NoError(t, ctx.Err())
					expire()
					return errors.Join(access.ErrForbidden, ctx.Err())
				}
				if reads != 2 {
					return nil
				}
				require.NoError(t, ctx.Err())
				switch mode {
				case "expired_after_successful_read":
					expire()
				case "message_read_error":
					expire()
					return errors.Join(access.ErrForbidden, ctx.Err())
				case "parent_cancel":
					cancel()
				}
				return nil
			}}
			users := &checkpointProofUsers{
				webScopeUsers: h.webWorkspaceAccess.Users.(*webScopeUsers),
				beforeRead: func(ctx context.Context) error {
					switch mode {
					case "live_query_deadline":
						require.NoError(t, ctx.Err(), "the lookup starts before expiry")
						expire()
					case "live_revocation":
						require.NoError(t, ctx.Err())
						user.IsActive = false
						expire()
						return nil // The real resolver will see the revoked row.
					}
					return ctx.Err()
				},
			}
			h.webWorkspaceAccess.Users = users
			output := &checkpointProofEvents{streamProofEvents: base, sourceWrite: func(ctx context.Context) error {
				require.Equal(t, "uncertain_write", mode)
				require.NoError(t, ctx.Err())
				expire()
				return ctx.Err()
			}}
			stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
			// Reuse an already-stored pending proof so this frame has no
			// evidence update or source append before the checkpoint.
			messages.row.ExecutionContext.KnowledgeEvidence = refs
			messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
			stream.proofReady, stream.proofEvidence = true, refs
			manager := &scopedProofStreamManager{StreamManager: output, handler: h, stream: stream, tenant: 1}
			bus := event.NewEventBus()
			handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
				manager, bus, nil, nil, nil)
			bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
			ctx := event.CapturePublications(event.PublicationParent(phase, parent))
			err := bus.Emit(ctx, event.Event{
				ID: "draft", Type: event.EventAgentFinalAnswer, SessionID: "s",
				Data: event.AgentFinalAnswerData{Content: "synthetic draft!"},
			})
			captured := event.PublicationFailure(ctx)
			require.True(t, event.IsPublicationFailure(captured))
			require.Empty(t, handler.finalAnswer)
			require.Zero(t, messages.updates)
			if mode == "expired_after_successful_read" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.True(t, event.IsUncommittedPhaseDeadline(captured))
				require.Equal(t, 2, messages.gets)
				require.Zero(t, users.reads, "the expired frame must never enter live proof")
				require.Zero(t, output.sourceAttempts)
				require.Zero(t, messages.clears)
				require.Empty(t, base.events)
				require.False(t, stream.proofSealed)
				require.Nil(t, stream.getFailureTerminal())
				require.NoError(t, parent.Err())
				return
			}
			require.ErrorIs(t, err, access.ErrForbidden)
			require.False(t, event.IsUncommittedPhaseDeadline(captured))
			if mode == "message_read_error" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Zero(t, users.reads)
				require.Zero(t, output.sourceAttempts)
				require.Zero(t, messages.clears)
				require.Empty(t, base.events)
				require.False(t, stream.proofSealed)
				require.NoError(t, parent.Err())
				return
			}
			if mode == "mixed_live_denial" {
				require.Equal(t, 3, messages.gets)
				require.Zero(t, users.reads)
			} else {
				require.Positive(t, users.reads)
			}
			require.True(t, stream.proofSealed)
			require.Equal(t, 1, messages.clears)
			require.ErrorIs(t, parent.Err(), context.Canceled)
			terminal := stream.getFailureTerminal()
			require.NotNil(t, terminal)
			require.Equal(t, "access_denied", terminal.Code)
			require.Len(t, base.events, 1)
			require.Equal(t, types.ResponseTypeError, base.events[0].Type)
			if mode == "uncertain_write" {
				require.Equal(t, 1, output.sourceAttempts)
			} else {
				require.Zero(t, output.sourceAttempts)
			}
		})
	}
}

const (
	checkpointDraft = "synthetic draft!"
	checkpointFinal = "synthetic final!"
)

type checkpointRecoveryChat struct {
	*synthesisRevocationChat
	deadlines []time.Time
}

func (m *checkpointRecoveryChat) ChatStream(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	deadline, _ := ctx.Deadline()
	m.deadlines = append(m.deadlines, deadline)
	if len(m.opts) == 0 {
		return m.synthesisRevocationChat.ChatStream(ctx, messages, opts)
	}
	m.opts = append(m.opts, opts)
	ch := make(chan types.StreamResponse, 2)
	switch len(m.opts) {
	case 2:
		ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: checkpointDraft}
	case 3:
		ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: checkpointFinal}
		ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"}
	default:
		return nil, errors.New("unexpected checkpoint recovery request")
	}
	close(ch)
	return ch, nil
}

func TestScopedStreamPreLiveProofCheckpointKeepsBoundedSynthesis(t *testing.T) {
	for _, mode := range []string{"authorized", "revoked_before_synthesis"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, stream, messages, base, user, _ := scopedStreamFixture(t)
				docs := synthesisRevocationDocuments{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
				uncited := *docs.row
				uncited.ID = "synthetic-uncited"
				docs.uncited = &uncited
				h.knowledgeService = docs
				ws, err := access.WebWorkspaceAccessFromContext(root)
				require.NoError(t, err)
				kbs := h.knowledgebaseService.(streamProofKBs)
				scope, err := access.NewWebKnowledgeReadScope(root, ws,
					[]*types.KnowledgeBase{kbs.byID[docs.row.KnowledgeBaseID]}, kbs, nil, docs)
				require.NoError(t, err)
				root, err = scope.Context(root)
				require.NoError(t, err)
				parent, cancel := context.WithCancel(root)
				defer cancel()
				stream.cancel = cancel
				stream.setKnowledgeEvidenceProvider(scope.EvidenceSnapshot)
				registry := agenttools.NewToolRegistry()
				search := &synthesisRevocationSearch{
					BaseTool: agenttools.NewBaseTool(agenttools.ToolSearchKnowledge, "synthetic search",
						json.RawMessage(`{"type":"object"}`)),
					scope: scope, docs: docs,
				}
				registry.RegisterTool(search)
				h.messageService = &checkpointProofMessages{streamProofMessages: messages, afterRead: func(
					ctx context.Context, reads int,
				) error {
					if reads == 2 {
						require.NoError(t, ctx.Err())
						// The real retrieval timer expires during the second
						// read, but the completed query can still return its row.
						<-ctx.Done()
						require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					}
					return nil
				}}
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
					manager, bus, nil, nil, nil)
				drafts := 0
				bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					err := handler.handleFinalAnswer(ctx, evt)
					if evt.Data.(event.AgentFinalAnswerData).Content == checkpointDraft {
						drafts++
						require.True(t, event.IsUncommittedPhaseDeadline(err))
						require.NoError(t, parent.Err())
						require.Empty(t, base.events)
						require.Zero(t, messages.clears)
						require.False(t, stream.proofSealed)
						if mode == "revoked_before_synthesis" {
							user.IsActive = false
						}
					}
					return err
				})
				model := &checkpointRecoveryChat{synthesisRevocationChat: &synthesisRevocationChat{}}
				engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 2}, model, registry, bus,
					nil, nil, "s", "")
				require.NotNil(t, engine)
				state, executeErr := engine.Execute(parent, "s", "m", "synthetic question", nil)
				require.Equal(t, 1, search.calls)
				require.Equal(t, 1, drafts)
				require.Len(t, model.opts, 3, "one search, one expired round and one synthesis")
				require.NotEmpty(t, model.opts[1].Tools)
				require.Empty(t, model.opts[2].Tools)
				require.Equal(t, "none", model.opts[2].ToolChoice)
				require.False(t, model.deadlines[1].IsZero())
				require.Equal(t, 60*time.Second, model.deadlines[2].Sub(model.deadlines[1]))
				if mode == "revoked_before_synthesis" {
					require.Error(t, executeErr)
					require.Nil(t, state)
					require.True(t, stream.proofSealed)
					require.Empty(t, handler.finalAnswer)
					for _, frame := range base.events {
						require.Equal(t, types.ResponseTypeError, frame.Type)
					}
					return
				}
				require.NoError(t, executeErr)
				require.NotNil(t, state)
				require.True(t, state.IsComplete)
				require.Equal(t, checkpointFinal, state.FinalAnswer)
				require.Equal(t, checkpointFinal, handler.finalAnswer)
				require.Zero(t, messages.clears)
				require.Len(t, base.events, 2)
				require.Equal(t, checkpointFinal, base.events[0].Content)
				require.False(t, base.events[0].Done)
				require.True(t, base.events[1].Done)
				require.NoError(t, parent.Err())
			})
		})
	}
}
