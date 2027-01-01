package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type streamTerminalChat struct {
	synthesisRevocationChat
	reason string
}

func (m *streamTerminalChat) ChatStream(
	_ context.Context, _ []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if len(m.opts) != 0 {
		return nil, errors.New("unexpected retry or synthesis")
	}
	m.opts = append(m.opts, opts)
	frames := make(chan types.StreamResponse, 3)
	frames <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "  ok <th<think>inner</think>"}
	frames <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "in"}
	frames <- types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer, Content: "k>private", Done: true, FinishReason: m.reason,
	}
	close(frames)
	return frames, nil
}

type streamTerminalMessages struct{ ordinaryProgressMessages }

func (m streamTerminalMessages) UpdateMessage(ctx context.Context, row *types.Message) error {
	if err := m.ordinaryProgressMessages.UpdateMessage(ctx, row); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.row.AgentSteps = slices.Clone(row.AgentSteps)
	return nil
}

func TestStreamTerminalSafeScopedPersistence(t *testing.T) {
	for _, reason := range []string{"stop", "length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			h, root, s, messages, _, _, _ := scopedStreamFixture(t)
			// Production middleware binds the assistant's request ID before Execute.
			root = context.WithValue(root, types.RequestIDContextKey, s.assistantMessage.RequestID)
			docs := h.knowledgeService.(streamProofDocuments)
			kbs := h.knowledgebaseService.(streamProofKBs)
			ws, err := access.WebWorkspaceAccessFromContext(root)
			require.NoError(t, err)
			scope, err := access.NewWebKnowledgeReadScope(root, ws,
				[]*types.KnowledgeBase{kbs.byID[docs.row.KnowledgeBaseID]}, kbs, nil, docs)
			require.NoError(t, err)
			require.NoError(t, scope.CheckDocument(root, docs.row))
			root, err = scope.Context(root)
			require.NoError(t, err)
			requestID, ok := types.RequestIDFromContext(root)
			require.True(t, ok)
			require.Equal(t, s.assistantMessage.RequestID, requestID)
			s.asyncCtx = root
			s.setKnowledgeEvidenceProvider(scope.EvidenceSnapshot)
			h.messageService = streamTerminalMessages{ordinaryProgressMessages{messages}}
			store := stream.NewMemoryStreamManager()
			manager := &scopedProofStreamManager{StreamManager: store, handler: h, stream: s, tenant: 1}
			bus := event.NewEventBus()
			handler := NewAgentStreamHandler(root, "s", "m", "r", 1, time.Time{},
				s.assistantMessage, manager, bus, nil, nil, nil)
			handler.streamContext, s.streamHandler = s, handler
			handler.Subscribe()
			model := &streamTerminalChat{reason: reason}
			engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 10}, model,
				agenttools.NewToolRegistry(), bus, nil, nil, "s", "")
			require.NotNil(t, engine)

			state, err := engine.Execute(root, "s", "m", "question", nil)
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Len(t, model.opts, 1)
			require.Equal(t, "  ok ", state.FinalAnswer)
			require.NotNil(t, state.UsageSettlement)
			require.True(t, state.UsageSettlement.Matches("s", "m", requestID))
			require.NotNil(t, handler.usageSettlement, "the real completion must pass the request binding gate")
			require.True(t, handler.usageSettlement.Matches("s", "m", requestID))
			require.Equal(t, state.UsageSettlement.TurnID, handler.usageSettlement.TurnID)
			require.Equal(t, state.FinalAnswer, s.assistantMessage.Content)
			h.completeStreamAssistantMessage(root, s, "", "")
			require.Nil(t, s.getFailureTerminal())
			require.Equal(t, 1, messages.messageUpdates)
			require.True(t, messages.row.IsCompleted)
			require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
			require.NoError(t, h.authorizeStreamMessage(root, messages.row))
			require.Equal(t, "  ok ", messages.row.Content)
			require.Len(t, messages.row.AgentSteps, 1)
			require.Equal(t, "  ok ", messages.row.AgentSteps[0].Thought)
			frames, _, err := store.GetEvents(root, "s", "m", 0)
			require.NoError(t, err)
			var published strings.Builder
			var thinking strings.Builder
			done, complete := 0, 0
			for _, frame := range frames {
				require.NotContains(t, frame.Content, "private")
				if frame.Type != types.ResponseTypeThinking {
					require.NotContains(t, frame.Content, "inner")
				}
				switch frame.Type {
				case types.ResponseTypeThinking:
					thinking.WriteString(frame.Content)
				case types.ResponseTypeAnswer:
					published.WriteString(frame.Content)
					if frame.Done {
						done++
					}
				case types.ResponseTypeComplete:
					complete++
				}
			}
			require.Equal(t, "inner", thinking.String(), "inline reasoning uses only the thinking channel")
			require.Equal(t, messages.row.Content, published.String())
			require.Equal(t, 1, done)
			require.Equal(t, 1, complete)
		})
	}
}
