package session

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type synthesisEvidenceDocumentRead struct {
	streamProofDocuments
	read func(context.Context) (*types.Knowledge, error)
}

func (d *synthesisEvidenceDocumentRead) GetKnowledgeByIDOnly(
	ctx context.Context, id string,
) (*types.Knowledge, error) {
	if d.read != nil {
		return d.read(ctx)
	}
	return d.streamProofDocuments.GetKnowledgeByIDOnly(ctx, id)
}

func TestScopedStreamSynthesisEvidenceDeadline(t *testing.T) {
	for _, tc := range []struct {
		mode, code, origin string
	}{
		{"server_checkpoint", "synthesis_failed", "synthesis"},
		{"bare_query", "access_denied", "none"},
		{"concurrent_query", "access_denied", "none"},
		{"live_revocation", "access_denied", "none"},
		{"mixed_denial", "access_denied", "none"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
				ws, err := access.WebWorkspaceAccessFromContext(root)
				require.NoError(t, err)
				kbs := h.knowledgebaseService.(streamProofKBs)
				docs := &synthesisEvidenceDocumentRead{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
				readScope, err := access.NewWebKnowledgeReadScope(root, ws,
					[]*types.KnowledgeBase{kbs.byID[docs.row.KnowledgeBaseID]}, kbs, nil, docs)
				require.NoError(t, err)
				root, err = readScope.Context(root)
				require.NoError(t, err)
				require.NoError(t, readScope.CheckDocument(root, docs.row))
				stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
					evidence, err := readScope.EvidenceSnapshot(ctx)
					fields := scopedPublicationFailureFields(ctx, err, time.Now(), time.Now())
					require.Equal(t, tc.mode != "bare_query", fields["synthesis_timer_fired"])
					require.Equal(t, tc.code == "synthesis_failed", fields["synthesis_evidence_checkpoint"])
					return evidence, err
				})
				messages.row.ExecutionContext.KnowledgeEvidence = refs
				messages.row.ExecutionContext.KnowledgeEvidenceVerified = true

				parent, cancelParent := context.WithCancel(root)
				defer cancelParent()
				stream.cancel = cancelParent
				phase, cancelPhase := event.WithSynthesisPublicationDeadline(parent, time.Now().Add(time.Minute))
				defer cancelPhase()
				reads := 0
				docs.read = func(ctx context.Context) (*types.Knowledge, error) {
					reads++
					if reads > 1 {
						return docs.row, nil
					}
					require.NoError(t, parent.Err())
					require.NoError(t, ctx.Err(), "the live document read starts before the phase expires")
					if tc.mode == "bare_query" {
						return nil, context.DeadlineExceeded
					}
					<-ctx.Done()
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					require.NoError(t, parent.Err(), "the synthesis timer expires before the authorization parent")
					switch tc.mode {
					case "concurrent_query":
						return nil, ctx.Err()
					case "mixed_denial":
						return nil, errors.Join(ctx.Err(), access.ErrForbidden)
					case "live_revocation":
						user.IsActive = false
					}
					return docs.row, nil
				}
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
					manager, bus, nil, nil, nil)
				handler.streamContext = stream
				stream.streamHandler = handler
				bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
				bus.On(event.EventError, handler.handleError)
				ctx := event.CapturePublications(event.PublicationParent(phase, parent))
				err = bus.Emit(ctx, event.Event{
					ID: "candidate", Type: event.EventAgentFinalAnswer, SessionID: "s",
					Data: event.AgentFinalAnswerData{Content: "synthetic candidate"},
				})
				if tc.code == "synthesis_failed" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.NotErrorIs(t, err, access.ErrForbidden)
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				require.True(t, event.IsPublicationFailure(event.PublicationFailure(ctx)))
				require.False(t, event.IsUncommittedPhaseDeadline(err))
				require.True(t, stream.proofSealed)
				require.ErrorIs(t, parent.Err(), context.Canceled)
				expectedReads := 1
				if tc.code == "synthesis_failed" {
					expectedReads = 2
				}
				require.Equal(t, expectedReads, reads)
				require.Equal(t, 1, messages.clears)
				require.Zero(t, messages.updates)
				require.Empty(t, handler.finalAnswer)
				require.Empty(t, messages.row.Content)
				require.Empty(t, messages.row.KnowledgeReferences)
				require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				require.Len(t, base.events, 1)
				require.Equal(t, types.ResponseTypeError, base.events[0].Type)
				require.NotContains(t, base.events[0].Content, "synthetic candidate")
				require.Len(t, base.events[0].Data, 1)
				frameTerminal := safeFailureTerminalValue(base.events[0].Data["failure"])
				require.NotNil(t, frameTerminal)
				require.Equal(t, tc.code, frameTerminal.Code)
				require.Equal(t, tc.origin, frameTerminal.DeadlineOrigin)

				require.NoError(t, bus.Emit(parent, event.Event{
					ID: "follow-up", Type: event.EventError,
					Data: event.ErrorData{
						Stage: "agent_execution", ErrorCode: "cancelled", StopReason: "parent_cancelled",
						DeadlineOrigin: "parent", TotalSteps: 7, ToolCalls: 12,
					},
				}))
				require.NoError(t, bus.Emit(parent, event.Event{
					ID: "late", Type: event.EventAgentFinalAnswer, SessionID: "s",
					Data: event.AgentFinalAnswerData{Content: "synthetic late candidate", Done: true},
				}))
				for _, frame := range base.events {
					require.Equal(t, types.ResponseTypeError, frame.Type)
				}
				h.completeStreamAssistantMessage(parent, stream, "", "")
				require.Equal(t, 1, messages.finalizeCalls)
				require.Zero(t, messages.messageUpdates)
				terminal := messages.row.ExecutionContext.ExecutionTerminal
				require.NotNil(t, terminal)
				require.Equal(t, tc.code, terminal.Code)
				require.Equal(t, tc.origin, terminal.DeadlineOrigin)
				require.Equal(t, 7, terminal.TotalSteps)
				require.Equal(t, 12, terminal.ToolCalls)
				if tc.code == "synthesis_failed" {
					require.Equal(t, "final_answer", terminal.Stage)
					require.Equal(t, "synthesis_failed", terminal.StopReason)
				}
				require.Equal(t, expectedReads, reads,
					"failure finalization cannot retry evidence or reuse the candidate",
				)
			})
		})
	}
}
