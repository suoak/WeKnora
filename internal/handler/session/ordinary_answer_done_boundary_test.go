package session

import (
	"context"
	"errors"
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

type ordinaryAnswerDoneStore struct {
	*stream.MemoryStreamManager
	ackErr   error
	attempts int
}

func (s *ordinaryAnswerDoneStore) AppendEvent(ctx context.Context, sessionID, messageID string,
	frame interfaces.StreamEvent,
) error {
	if frame.Type != types.ResponseTypeAnswer || !frame.Done {
		return s.MemoryStreamManager.AppendEvent(ctx, sessionID, messageID, frame)
	}
	s.attempts++
	if err := s.MemoryStreamManager.AppendEvent(ctx, sessionID, messageID, frame); err != nil {
		return err
	}
	return s.ackErr
}

func TestOrdinaryAnswerDoneScopedPublicationBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wantDone int
	}{
		{name: "revoked_before_live_proof", wantDone: 0},
		{name: "stored_with_lost_acknowledgement", wantDone: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, streamCtx, messages, _, user, refs := scopedStreamFixture(t)
				ackErr := errors.New("answer Done write acknowledgement lost")
				store := &ordinaryAnswerDoneStore{
					MemoryStreamManager: stream.NewMemoryStreamManager(), ackErr: ackErr,
				}
				h.streamManager = store
				streamCtx.asyncCtx, streamCtx.cancel = context.WithCancel(root)
				defer streamCtx.cancel()
				streamCtx.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
					return refs, nil
				})
				producer := &scopedProofStreamManager{StreamManager: store, handler: h, stream: streamCtx, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(streamCtx.asyncCtx, "s", "m", "r", 1, time.Time{},
					streamCtx.assistantMessage, producer, bus, nil, nil, nil)
				handler.streamContext = streamCtx
				streamCtx.streamHandler = handler
				handler.Subscribe()

				start := time.Now()
				phase, window := answerwindow.New(streamCtx.asyncCtx, streamCtx.asyncCtx,
					start.Add(180*time.Second), start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(phase)
				time.Sleep(160 * time.Second)
				require.NoError(t, bus.Emit(phase, event.Event{
					ID: "answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
					Data: event.AgentFinalAnswerData{Content: "Authorized first body"},
				}))
				require.NoError(t, window.AuthorizedBody(time.Now()))
				time.Sleep(30 * time.Second)
				synctest.Wait()
				require.True(t, window.Locked())
				require.NoError(t, bus.Emit(phase, event.Event{
					ID: "refs", Type: event.EventAgentReferences, SessionID: "s",
					Data: event.AgentReferencesData{References: []*types.SearchResult(refs)},
				}))
				before, _, err := store.GetEvents(root, "s", "m", 0)
				require.NoError(t, err)
				require.Len(t, before, 2)
				require.Equal(t, types.ResponseTypeAnswer, before[0].Type)
				require.False(t, before[0].Done)
				require.Equal(t, types.ResponseTypeReferences, before[1].Type)
				require.Equal(t, refs, before[1].Data["references"])
				require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				require.Zero(t, messages.clears)

				revokedDuringRead := false
				if tc.wantDone == 0 {
					// The two pending-row reads precede the final live proof's row read.
					liveProofRead := messages.gets + 3
					messages.onGet = func(read int) {
						if read == liveProofRead {
							user.IsActive = false
							revokedDuringRead = true
						}
					}
				}
				err = bus.Emit(event.AnswerCommitted(phase), event.Event{
					ID: "answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
					Data: event.AgentFinalAnswerData{Done: true},
				})
				require.Equal(t, tc.wantDone == 0, revokedDuringRead)
				require.ErrorIs(t, err, access.ErrForbidden)
				require.NotErrorIs(t, err, ackErr)
				failure := event.PublicationFailure(phase)
				require.True(t, event.IsPublicationFailure(failure))
				require.False(t, event.IsUncommittedPhaseDeadline(failure))
				require.ErrorIs(t, failure, access.ErrForbidden)
				require.True(t, streamCtx.proofSealed)
				require.False(t, streamCtx.proofFinished)
				require.ErrorIs(t, streamCtx.asyncCtx.Err(), context.Canceled)
				require.Equal(t, 1, messages.clears)
				require.Zero(t, messages.finalizeCalls)

				require.NoError(t, bus.Emit(root, event.Event{
					Type: event.EventAgentComplete, SessionID: "s",
					Data: event.AgentCompleteData{MessageID: "m"},
				}))
				h.completeStreamAssistantMessage(root, streamCtx, "test question", "")
				require.Equal(t, 1, messages.finalizeCalls)
				require.Equal(t, "s", messages.finalizeSession)
				require.Equal(t, "m", messages.finalizeID)
				require.Equal(t, "r", messages.finalizeRequest)
				require.Zero(t, messages.messageUpdates)
				require.Empty(t, handler.finalAnswer)
				require.Empty(t, handler.knowledgeRefs)
				require.True(t, messages.row.IsCompleted)
				require.Empty(t, messages.row.Content)
				require.Empty(t, messages.row.KnowledgeReferences)
				require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				terminal := messages.row.ExecutionContext.ExecutionTerminal
				require.NotNil(t, terminal)
				require.Equal(t, types.MessageExecutionTerminalStateFailed, terminal.State)
				require.Equal(t, "access_denied", terminal.Code)
				require.Equal(t, "access_denied", terminal.StopReason)

				after, _, err := store.GetEvents(root, "s", "m", len(before))
				require.NoError(t, err)
				require.Equal(t, tc.wantDone, store.attempts)
				require.Len(t, after, tc.wantDone+1)
				if tc.wantDone == 1 {
					require.Equal(t, "answer", after[0].ID)
					require.Equal(t, types.ResponseTypeAnswer, after[0].Type)
					require.True(t, after[0].Done, "the store kept the Done whose acknowledgement was lost")
				}
				errorFrame := after[tc.wantDone]
				require.Equal(t, types.ResponseTypeError, errorFrame.Type)
				require.True(t, errorFrame.Done)
				wireFailure := safeFailureTerminalValue(errorFrame.Data["failure"])
				require.NotNil(t, wireFailure)
				require.Equal(t, "access_denied", wireFailure.Code)
			})
		})
	}
}
