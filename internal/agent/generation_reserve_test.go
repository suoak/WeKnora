package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// reserveRegressionChat reproduces four slow retrieval/rerank batches. An
// additional ordinary think consumes the shorter parent's remaining minute;
// the finalizer can produce text only if scheduling preserves that minute.
type reserveRegressionChat struct {
	*mockChat
	clock *virtualClock
	ordinary, final int
}

func (m *reserveRegressionChat) ChatStream(ctx context.Context, messages []chat.Message, opts *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	if opts.ToolChoice == "none" {
		m.final++
		return m.mockChat.ChatStream(ctx, messages, opts)
	}
	m.ordinary++
	if m.ordinary > 4 {
		m.clock.Advance(60 * time.Second)
		return nil, context.DeadlineExceeded
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func TestGenerationReserveFourReranksPreserveFinalBody(t *testing.T) {
	clock := newVirtualClock()
	start := clock.Now()
	model := &reserveRegressionChat{mockChat: &mockChat{}, clock: clock}
	for i := 0; i < 4; i++ {
		model.responses = append(model.responses, retrievalToolResponse(fmt.Sprint("search-", i), "search_knowledge", `{"query":"new lead"}`))
	}
	model.responses = append(model.responses, plainAnswerResponse("Verified evidence summary"))
	e := newTestEngine(t, model, withMaxIterations(10))
	e.now = clock.Now
	e.toolRegistry = agenttools.NewToolRegistry()
	tool := newResultSequenceTool("search_knowledge", func(i int) map[string]any {
		return map[string]any{"results": []map[string]any{{
			"chunk_id": fmt.Sprint("chunk-", i), "knowledge_id": "doc", "content": "verified body",
		}}}
	})
	tool.onCall = func(int) { clock.Advance(35 * time.Second) }
	e.toolRegistry.RegisterTool(tool)
	parent, cancel := context.WithDeadline(context.Background(), start.Add(200*time.Second))
	defer cancel()
	var answers []event.AgentFinalAnswerData
	settled := 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(context.Context, event.Event) error { settled++; return nil })
	s, err := e.executeLoop(parent, &types.AgentState{}, "summarize", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 4, tool.count())
	require.Equal(t, 4, model.ordinary)
	require.Equal(t, 1, model.final)
	require.True(t, s.IsComplete)
	require.Equal(t, "Verified evidence summary", s.FinalAnswer)
	body, done := terminalAnswerSnapshot(answers)
	require.Equal(t, s.FinalAnswer, body)
	require.Equal(t, 1, done)
	require.Equal(t, 1, settled)
}
