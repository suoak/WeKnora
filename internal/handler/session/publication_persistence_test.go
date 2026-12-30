package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type publicationFailureStore struct {
	*streamProofMessages
	clearErr         error
	readErrAtClear   error
	commitAtClear    string
	finalizeAttempts int
}

func (s *publicationFailureStore) ClearMessageEvidence(ctx context.Context, session, message string) error {
	if s.clearErr == nil {
		return s.streamProofMessages.ClearMessageEvidence(ctx, session, message)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clears++
	if s.commitAtClear != "" {
		s.row.IsCompleted = true
		s.row.Content = s.commitAtClear
	}
	s.readErr = s.readErrAtClear
	return s.clearErr
}

func (s *publicationFailureStore) GetMessage(context.Context, string, string) (*types.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readErr != nil {
		return nil, s.readErr
	}
	row := *s.row
	return &row, nil
}

func (s *publicationFailureStore) FinalizeMessageFailure(
	ctx context.Context, session, message, request string, payload []byte,
) error {
	s.finalizeAttempts++
	if s.clearErr != nil {
		// The real repository refuses a still-verified pending row. Do not let
		// this synthetic finalizer pretend an unavailable clear was successful.
		return s.clearErr
	}
	return s.streamProofMessages.FinalizeMessageFailure(ctx, session, message, request, payload)
}

type publicationFailureEvents struct {
	*streamProofEvents
	terminalErr     error
	terminalBounded bool
}

func (s *publicationFailureEvents) AppendEvent(ctx context.Context, session, message string,
	frame interfaces.StreamEvent,
) error {
	if frame.Type == types.ResponseTypeError {
		_, s.terminalBounded = ctx.Deadline()
		if s.terminalErr != nil {
			return s.terminalErr
		}
	}
	return s.streamProofEvents.AppendEvent(ctx, session, message, frame)
}

func TestPublicationErrorCallbackReturnsClearFailureAndBoundsTerminalDelivery(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	storage := &publicationFailureStore{
		streamProofMessages: messages, clearErr: errors.New("synthetic persistent clear failure"),
	}
	events := &publicationFailureEvents{streamProofEvents: base}
	h.messageService = storage
	manager := stream.streamHandler.streamManager.(*scopedProofStreamManager)
	manager.StreamManager = events
	err := stream.streamHandler.handleError(ctx, event.Event{
		Type: event.EventError, Data: event.ErrorData{ErrorCode: "execution_error", Error: "SYNTHETIC raw detail"},
	})
	require.ErrorIs(t, err, storage.clearErr)
	require.True(t, stream.proofSealed)
	require.True(t, events.terminalBounded, "failed clear cannot acquire an unbounded terminal-write window")
	require.Len(t, base.events, 1)
	require.Equal(t, types.ResponseTypeError, base.events[0].Type)
	require.NotContains(t, base.events[0].Content, "SYNTHETIC")
}

func TestPublicationDeadlineSealSurvivesCompletionAndPersistence(t *testing.T) {
	for _, mode := range []string{
		"stored", "clear_failed", "terminal_failed", "both_failed",
		"clear_and_read_failed", "committed_clear_and_read_failed",
	} {
		t.Run(mode, func(t *testing.T) {
			h, root, stream, messages, base, _ := newScopedFailureStream(t, 1)
			storage := &publicationFailureStore{streamProofMessages: messages}
			events := &publicationFailureEvents{streamProofEvents: base}
			readFails := mode == "clear_and_read_failed" || mode == "committed_clear_and_read_failed"
			if mode == "clear_failed" || mode == "both_failed" || readFails {
				storage.clearErr = errors.New("synthetic clear unavailable")
			}
			if readFails {
				storage.readErrAtClear = errors.New("synthetic state unavailable")
			}
			if mode == "committed_clear_and_read_failed" {
				storage.commitAtClear = "winning persisted answer"
			}
			if mode == "terminal_failed" || mode == "both_failed" {
				events.terminalErr = errors.New("synthetic terminal unavailable")
			}
			h.messageService = storage
			manager := stream.streamHandler.streamManager.(*scopedProofStreamManager)
			manager.StreamManager = events
			bus := event.NewEventBus()
			bus.On(event.EventAgentFinalAnswer, stream.streamHandler.handleFinalAnswer)
			bus.On(event.EventAgentComplete, stream.streamHandler.handleComplete)
			bus.On(event.EventError, stream.streamHandler.handleError)
			require.Same(t, stream, stream.streamHandler.streamContext)
			require.NoError(t, bus.Emit(root, event.Event{
				ID: "published", Type: event.EventAgentFinalAnswer,
				Data: event.AgentFinalAnswerData{Content: "SYNTHETIC published partial body"},
			}))
			require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
			require.Len(t, base.events, 1, "a source frame was actually published before the failure")
			parent := &publicationDeadlineGate{
				Context: root, done: make(chan struct{}), deadline: time.Now().Add(time.Hour),
			}
			defer parent.expire()
			stream.cancel = parent.expire
			entered := make(chan struct{})
			stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
				close(entered)
				<-ctx.Done()
				return nil, event.CheckPublication(ctx)
			})
			finished := make(chan error, 1)
			go func() {
				ctx := event.PublicationParent(parent, parent)
				finished <- bus.Emit(ctx, event.Event{
					ID: "pending", Type: event.EventAgentFinalAnswer,
					Data: event.AgentFinalAnswerData{Content: "SYNTHETIC must not publish"},
				})
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("publication did not reach the evidence gate")
			}
			parent.expire()
			var publicationErr error
			select {
			case publicationErr = <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("publication did not settle after controlled expiration")
			}
			require.ErrorIs(t, publicationErr, context.DeadlineExceeded)
			if storage.clearErr != nil {
				require.ErrorIs(t, publicationErr, storage.clearErr)
			}
			if events.terminalErr != nil {
				require.ErrorIs(t, publicationErr, events.terminalErr)
			}
			if readFails {
				require.ErrorIs(t, publicationErr, storage.readErrAtClear)
				require.True(t, events.terminalBounded)
			}
			require.True(t, stream.proofSealed)
			require.Equal(t, 1, messages.clears)
			require.Equal(t, "deadline_exceeded", stream.getFailureTerminal().Code)
			beforeLate := len(base.events)
			require.Error(t, manager.AppendEvent(root, "s", "m", interfaces.StreamEvent{
				Type: types.ResponseTypeAnswer, Content: "SYNTHETIC sealed late body",
			}))
			require.Equal(t, beforeLate, len(base.events), "the local sealed producer cannot append again")
			if readFails {
				// The real error callback can run while the proof DB remains down.
				_ = bus.Emit(root, event.Event{
					Type: event.EventError, Data: event.ErrorData{ErrorCode: "deadline_exceeded"},
				})
				require.ErrorIs(t, messages.readErr, storage.readErrAtClear)
			}
			require.NoError(t, bus.Emit(root, event.Event{
				Type: event.EventAgentComplete, Data: event.AgentCompleteData{
					MessageID: "m", FinalAnswer: "SYNTHETIC late complete body", TotalSteps: 7,
					TotalDurationMs: 241181, Usage: &types.TokenUsage{TotalTokens: 17},
					Failure: &types.MessageExecutionTerminal{
						Code: "cancelled", Stage: "agent_execution",
						StopReason: "parent_cancelled", DeadlineOrigin: "parent",
					},
				},
			}))
			require.Equal(t, "deadline_exceeded", stream.assistantMessage.ExecutionContext.ExecutionTerminal.Code)
			require.Empty(t, stream.assistantMessage.Content)
			require.Empty(t, stream.assistantMessage.KnowledgeReferences)
			require.Empty(t, stream.streamHandler.finalAnswer)
			frameCount := len(base.events)
			h.completeStreamAssistantMessage(root, stream, "", "")
			require.Equal(t, 1, storage.finalizeAttempts)
			require.Equal(t, frameCount, len(base.events), "failure persistence never announces success")
			require.Zero(t, messages.messageUpdates, "the success-style write must not be used")
			if storage.clearErr == nil {
				require.Len(t, messages.finalizePayloads, 1)
				var persisted types.MessageExecutionTerminal
				require.NoError(t, json.Unmarshal(messages.finalizePayloads[0], &persisted))
				require.Equal(t, "deadline_exceeded", persisted.Code)
				require.Equal(t, "parent", persisted.DeadlineOrigin)
				require.Equal(t, 7, persisted.TotalSteps)
				require.True(t, persisted.UsageComplete)
				replay := continueScopedFixture(root, t, h, "")
				require.Equal(t, http.StatusForbidden, replay.Code)
				require.NotContains(t, replay.Body.String(), "SYNTHETIC")
			} else {
				require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified,
					"this fixture explicitly retains the unresolved durable-proof boundary")
				require.Nil(t, messages.row.ExecutionContext.ExecutionTerminal)
				if events.terminalErr == nil {
					messages.readErr = nil
					replayCtx, cancelReplay := context.WithTimeout(root, time.Second)
					defer cancelReplay()
					replay := continueScopedFixture(replayCtx, t, h, "")
					require.Equal(t, http.StatusOK, replay.Code)
					frames := stopFramesFromBody(t, replay.Body.String())
					require.NotContains(t, replay.Body.String(), "SYNTHETIC")
					if storage.commitAtClear != "" {
						require.True(t, messages.row.IsCompleted)
						require.Equal(t, storage.commitAtClear, messages.row.Content)
						require.Len(t, frames, 1)
						require.Equal(t, "complete", frames[0]["response_type"])
						payload, ok := frames[0]["data"].(map[string]interface{})
						require.True(t, ok)
						require.Equal(t, storage.commitAtClear, payload["final_content"])
						h.webWorkspaceAccess.Users.(*webScopeUsers).users["user-a"].IsActive = false
						denied := continueScopedFixture(root, t, h, "")
						require.Equal(t, http.StatusForbidden, denied.Code)
						require.NotContains(t, denied.Body.String(), storage.commitAtClear)
						require.NotContains(t, denied.Body.String(), "SYNTHETIC")
					} else {
						require.Len(t, frames, 1, "a recorded failure event suppresses the buffered source")
						require.Equal(t, "error", frames[0]["response_type"])
					}
				}
			}
			for _, frame := range base.events[1:] {
				require.NotEqual(t, types.ResponseTypeAnswer, frame.Type)
				require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
				require.NotContains(t, frame.Content, "SYNTHETIC")
			}
		})
	}
}

func TestPublicationSealedCauseKeepsStopAndDenialPriority(t *testing.T) {
	deadline := &types.MessageExecutionTerminal{
		Code: "deadline_exceeded", StopReason: "overall_deadline", DeadlineOrigin: "parent",
	}
	stop := &types.MessageExecutionTerminal{Code: "cancelled", StopReason: "parent_cancelled", DeadlineOrigin: "parent"}
	denied := &types.MessageExecutionTerminal{
		Code: "access_denied", StopReason: "access_denied", DeadlineOrigin: "none",
	}
	lateCancellation := types.CloneMessageExecutionTerminal(stop)
	mergeSealedFailureCause(lateCancellation, deadline)
	require.Equal(t, "deadline_exceeded", lateCancellation.Code)
	firstStop := types.CloneMessageExecutionTerminal(stop)
	mergeSealedFailureCause(firstStop, stop)
	require.Equal(t, "cancelled", firstStop.Code)
	knownDenial := types.CloneMessageExecutionTerminal(denied)
	mergeSealedFailureCause(knownDenial, deadline)
	require.Equal(t, "access_denied", knownDenial.Code)
	require.Equal(t, "none", knownDenial.DeadlineOrigin)
}

func TestPublicationSuccessfulCompletionKeepsVerifiedAnswer(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	require.NoError(t, stream.streamHandler.handleFinalAnswer(ctx, event.Event{
		ID: "normal-answer", Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: "synthetic normal answer"},
	}))
	require.NoError(t, stream.streamHandler.handleComplete(ctx, event.Event{
		Type: event.EventAgentComplete,
		Data: event.AgentCompleteData{MessageID: "m", FinalAnswer: "synthetic normal answer"},
	}))
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Nil(t, stream.getFailureTerminal())
	require.Equal(t, "synthetic normal answer", messages.row.Content)
	require.True(t, messages.row.IsCompleted)
	require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, messages.row.ExecutionContext.ExecutionTerminal)
	require.Equal(t, 1, messages.messageUpdates)
	require.Zero(t, messages.finalizeCalls)
	for _, frame := range base.events {
		require.NotEqual(t, types.ResponseTypeError, frame.Type)
	}
}
