package session

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestScopedEvidenceProviderPhaseDeadlineSealsAndPersistsWithoutRecovery(t *testing.T) {
	for _, mode := range []string{
		"checkpoint", "bare_query", "bare_after_deadline", "denied", "mixed_denial", "unknown",
		"wrapped_checkpoint", "mixed_checkpoint", "foreign_frame", "parent_during_clear", "other_stage",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
				ws, err := access.WebWorkspaceAccessFromContext(root)
				require.NoError(t, err)
				kbs := h.knowledgebaseService.(streamProofKBs)
				docs := &synthesisEvidenceDocumentRead{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
				scope, err := access.NewWebKnowledgeReadScope(root, ws,
					[]*types.KnowledgeBase{kbs.byID[docs.row.KnowledgeBaseID]}, kbs, nil, docs)
				require.NoError(t, err)
				root, err = scope.Context(root)
				require.NoError(t, err)
				require.NoError(t, scope.CheckDocument(root, docs.row))
				parent, cancelParent := context.WithCancel(root)
				defer cancelParent()
				stream.asyncCtx, stream.cancel = parent, cancelParent
				phase, cancelPhase := context.WithTimeout(parent, time.Minute)
				defer cancelPhase()
				reads := 0
				docs.read = func(ctx context.Context) (*types.Knowledge, error) {
					reads++
					if reads > 1 {
						return docs.row, nil
					}
					require.NoError(t, ctx.Err(), "the real provider read starts before the phase deadline")
					if mode == "bare_query" {
						return nil, context.DeadlineExceeded
					}
					<-ctx.Done()
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					require.NoError(t, parent.Err())
					switch mode {
					case "bare_after_deadline":
						return nil, context.DeadlineExceeded
					case "mixed_denial":
						return nil, errors.Join(context.DeadlineExceeded, access.ErrForbidden)
					case "unknown":
						return nil, errors.New("PRIVATE provider dependency failed")
					case "denied":
						user.IsActive = false
					}
					return docs.row, nil
				}
				providerCalls := 0
				stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
					providerCalls++
					evidence, providerErr := scope.EvidenceSnapshot(ctx)
					if mode == "wrapped_checkpoint" {
						require.True(t, event.IsEvidenceProviderPhaseDeadline(ctx, providerErr))
						return nil, fmt.Errorf("PRIVATE unknown wrapper: %w", providerErr)
					}
					if mode == "mixed_checkpoint" {
						require.True(t, event.IsEvidenceProviderPhaseDeadline(ctx, providerErr))
						return nil, errors.Join(providerErr, access.ErrForbidden)
					}
					if mode == "foreign_frame" {
						other, done := event.PublicationContext(phase, parent)
						defer done()
						return nil, event.CheckEvidenceProviderPhaseDeadline(other)
					}
					return evidence, providerErr
				})
				messages.row.ExecutionContext.KnowledgeEvidence = refs
				messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
				if mode == "parent_during_clear" {
					h.messageService = &checkpointClearStore{streamProofMessages: messages, clear: func(
						ctx context.Context, session, message string,
					) error {
						cancelParent()
						return messages.ClearMessageEvidence(ctx, session, message)
					}}
				}
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
					manager, bus, nil, nil, nil)
				handler.streamContext, stream.streamHandler = stream, handler
				bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
				bus.On(event.EventError, handler.handleError)
				ctx := event.CapturePublications(event.PublicationParent(phase, parent))
				if mode == "other_stage" {
					// A valid provider fact cannot specialize canonical/persist/write failures.
					work, done := event.PublicationContext(phase, parent)
					defer done()
					time.Sleep(time.Minute)
					fact := event.CheckEvidenceProviderPhaseDeadline(work)
					require.True(t, event.IsEvidenceProviderPhaseDeadline(work, fact))
					err = manager.failLocked(work, "s", "m", messages, fact)
				} else {
					err = bus.Emit(ctx, event.Event{
						ID: "pending", Type: event.EventAgentFinalAnswer,
						Data: event.AgentFinalAnswerData{Content: "PRIVATE unwritten candidate"},
					})
				}
				require.Error(t, err)
				require.False(t, event.IsUncommittedPhaseDeadline(err), "no synthesis recovery")
				code, origin := "access_denied", "none"
				if mode == "checkpoint" {
					code, origin = "deadline_exceeded", "retrieval_child"
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.NotErrorIs(t, err, access.ErrForbidden)
					require.Equal(t, 2, reads, "both actual provider validation passes succeeded")
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				require.True(t, stream.proofSealed)
				require.ErrorIs(t, parent.Err(), context.Canceled)
				require.Equal(t, 1, messages.clears)
				require.Zero(t, messages.updates)
				require.Empty(t, handler.finalAnswer)
				require.Len(t, base.events, 1)
				require.Equal(t, types.ResponseTypeError, base.events[0].Type)
				require.True(t, base.events[0].Done)
				require.NotContains(t, base.events[0].Content, "PRIVATE")
				terminal := stream.getFailureTerminal()
				require.NotNil(t, terminal)
				require.Equal(t, code, terminal.Code)
				require.Equal(t, origin, terminal.DeadlineOrigin)
				// The engine reports the failed publication; it must not replace
				// the scoped terminal with its ensuing parent cancellation.
				require.NoError(t, bus.Emit(parent, event.Event{
					Type: event.EventError,
					Data: event.ErrorData{
						Stage: "agent_execution", ErrorCode: "cancelled", StopReason: "parent_cancelled",
						DeadlineOrigin: "parent",
					},
				}))
				before := len(base.events)
				require.NoError(t, bus.Emit(parent, event.Event{
					ID: "late", Type: event.EventAgentFinalAnswer,
					Data: event.AgentFinalAnswerData{Content: "PRIVATE forbidden follow-up", Done: true},
				}))
				require.ErrorIs(t, manager.AppendEvent(root, "s", "m", interfaces.StreamEvent{
					Type: types.ResponseTypeAnswer, Content: "PRIVATE direct follow-up",
				}), access.ErrForbidden)
				require.Len(t, base.events, before)
				h.completeStreamAssistantMessage(root, stream, "", "")
				require.Equal(t, 1, messages.finalizeCalls)
				require.Zero(t, messages.messageUpdates)
				require.Empty(t, messages.row.Content)
				require.Empty(t, messages.row.KnowledgeReferences)
				require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				require.Equal(t, code, messages.row.ExecutionContext.ExecutionTerminal.Code)
				require.Equal(t, origin, messages.row.ExecutionContext.ExecutionTerminal.DeadlineOrigin)
				if mode != "other_stage" {
					require.Equal(t, 1, providerCalls, "failure persistence cannot retry evidence")
				}
				reload := continueScopedFixture(root, t, h, "")
				require.Equal(t, http.StatusForbidden, reload.Code)
				require.NotContains(t, reload.Body.String(), "PRIVATE")
			})
		})
	}
}
