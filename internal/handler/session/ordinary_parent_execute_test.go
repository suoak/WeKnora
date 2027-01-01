package session

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type ordinaryParentSearch struct{ synthesisRevocationSearch }

func (s *ordinaryParentSearch) Execute(ctx context.Context, args json.RawMessage) (*types.ToolResult, error) {
	result, err := s.synthesisRevocationSearch.Execute(ctx, args)
	if err == nil {
		result.Data["mode"], result.Data["query"] = "semantic", "topic"
		result.Data["knowledge_base_ids"] = []string{s.docs.row.KnowledgeBaseID}
	}
	return result, err
}

func TestOrdinaryRenewedParentActualExecuteSealsBeforeFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, s, messages, _, _, _ := scopedStreamFixture(t)
		docs := synthesisRevocationDocuments{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
		uncited := *docs.row
		uncited.ID = "uncited-doc"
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
		root = context.WithValue(root, types.SessionTenantIDContextKey, uint64(1))
		root = context.WithValue(root, types.RequestIDContextKey, "r")
		s.assistantMessage.SessionID, s.assistantMessage.RequestID = "s", "r"
		parent, cancel := context.WithCancel(root)
		defer cancel()
		s.asyncCtx = parent
		s.setKnowledgeEvidenceProvider(scope.EvidenceSnapshot)
		storeMessages := &renewedAuthorityMessages{ordinaryProgressMessages: ordinaryProgressMessages{messages}}
		h.messageService = storeMessages
		queue := stream.NewMemoryStreamManager()
		producer := &scopedProofStreamManager{StreamManager: queue, handler: h, stream: s, tenant: 1}
		bus := event.NewEventBus()
		handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{},
			s.assistantMessage, producer, bus, nil, nil, nil)
		handler.streamContext, s.streamHandler = s, handler
		handler.Subscribe()
		published := make(chan context.Context, 2)
		bus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
			if evt.Data.(event.AgentFinalAnswerData).Content != "" {
				published <- ctx
			}
			return nil
		})
		var order []string
		verifiedAtComplete, sealedAtError := false, false
		var errorContext error
		bus.On(event.EventAgentComplete, func(context.Context, event.Event) error {
			order = append(order, "complete")
			messages.mu.Lock()
			verifiedAtComplete = messages.row.ExecutionContext.KnowledgeEvidenceVerified
			messages.mu.Unlock()
			return nil
		})
		bus.On(event.EventError, func(ctx context.Context, _ event.Event) error {
			order = append(order, "error")
			errorContext = ctx.Err()
			sealedAtError = s.proofSealed
			return nil
		})
		search := &ordinaryParentSearch{synthesisRevocationSearch: synthesisRevocationSearch{
			BaseTool: agenttools.NewBaseTool(agenttools.ToolSearchKnowledge, "fixture search",
				json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)),
			scope: scope, docs: docs,
		}}
		registry := agenttools.NewToolRegistry()
		registry.RegisterTool(search)
		model := &synthesisRevocationChat{stream: make(chan types.StreamResponse)}
		engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 10}, model, registry, bus, nil, nil, "s", "")
		require.NotNil(t, engine)
		engine.SetSteerSink(newSteerSink(root, "s", "r", s.assistantMessage, nil, queue))
		start := time.Now()
		executed := make(chan struct{})
		var executeErr error
		go func() {
			defer close(executed)
			_, executeErr = engine.Execute(parent, "s", "m", "topic", nil)
		}()
		var closeModel sync.Once
		defer func() {
			cancel()
			closeModel.Do(func() { close(model.stream) })
			select {
			case <-executed:
			case <-time.After(360 * time.Second):
				t.Error("real Execute did not exit during cleanup")
			}
		}()
		var phase context.Context
		for _, at := range []time.Duration{60 * time.Second, 120 * time.Second, 134 * time.Second, 170 * time.Second} {
			time.Sleep(time.Until(start.Add(at)))
			frame := types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "still progressing"}
			if at >= 134*time.Second {
				frame.ResponseType, frame.Content = types.ResponseTypeAnswer, `verified <ref id="c1"/>. `
			}
			select {
			case model.stream <- frame:
			case <-executed:
				t.Fatalf("real Execute ended before frame at %s: %v", at, executeErr)
			}
			if at >= 134*time.Second {
				select {
				case phase = <-published:
				case <-executed:
					t.Fatalf("real Execute ended before publication at %s: %v", at, executeErr)
				case <-time.After(300 * time.Second):
					t.Fatalf("body was not published at %s", at)
				}
			}
		}
		time.Sleep(time.Until(start.Add(200 * time.Second)))
		require.NoError(t, parent.Err())
		require.NoError(t, phase.Err())
		window := answerwindow.FromContext(phase)
		require.NotNil(t, window)
		require.EqualValues(t, 30000, window.DiagnosticFields(time.Now())["answer_window_remaining_ms"])
		cancel()
		closeModel.Do(func() { close(model.stream) })
		select {
		case <-executed:
		case <-time.After(360 * time.Second):
			t.Fatal("real Execute did not handle parent cancellation")
		}
		require.ErrorIs(t, executeErr, context.Canceled)
		require.Equal(t, []string{"complete", "error"}, order, "events come from Execute, not fixture injection")
		require.True(t, verifiedAtComplete, "Complete alone has not sealed the persisted source closure")
		require.ErrorIs(t, errorContext, context.Canceled, "EventBus delivers the actual canceled context")
		require.True(t, sealedAtError,
			"real Error subscriber clears evidence under its bounded uncanceled store context")
		require.Positive(t, messages.clears)
		require.Zero(t, messages.finalizeCalls)
		require.Len(t, model.opts, 2)
		require.Equal(t, 1, search.calls)
		h.completeStreamAssistantMessage(context.WithoutCancel(parent), s, "", "")
		require.Zero(t, storeMessages.unsealedFinalizes.Load())
		require.Equal(t, 1, messages.finalizeCalls)
		require.Zero(t, messages.messageUpdates)
		require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
		require.Empty(t, messages.row.Content)
		require.Empty(t, messages.row.KnowledgeReferences)
		require.NotNil(t, messages.row.ExecutionContext.ExecutionTerminal)
	})
}
