package agent

import (
	"context"
	"strings"
	"testing"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestStreamTerminalSafeOrdinaryProjection(t *testing.T) {
	for _, mode := range []string{"window", "no_window"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				body []string
				want string
			}{
				{"joined_marker", []string{"ok <th<think>inner</think>ink>private"}, "ok "},
				{"cross_feed_marker", []string{"ok <th<think>inner</think>", "in", "k>private"}, "ok "},
				{"literal_partial", []string{"ok <th", "i"}, "ok <thi"},
				{"early_terminal_cannot_release_marker", []string{"ok <th", "ink>private"}, "ok "},
				{"reasoning_partial", []string{"ok <think>inner</th", "i"}, "ok "},
				{"private_reference", []string{"ok <ref id=\"c", "999\"/>."}, "ok ."},
				{"long_indent", []string{strings.Repeat(" ", 2048) + "new"}, strings.Repeat(" ", 2048) + "new"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					frames := make([]types.StreamResponse, 0, len(tc.body)+1)
					for i, body := range tc.body {
						frame := types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: body}
						if i == 0 && tc.name == "early_terminal_cannot_release_marker" {
							frame.Done, frame.FinishReason = true, "stop"
						}
						frames = append(frames, frame)
					}
					frames = append(frames, types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
					})
					e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
					ctx := t.Context()
					if mode == "window" {
						phase, window := ordinaryCoalesceContext(ctx)
						ctx = phase
						defer window.Close()
					}
					var published strings.Builder
					e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
						published.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
						return nil
					})
					resp, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
					require.NoError(t, err)
					require.Equal(t, tc.want, published.String())
					require.Equal(t, tc.want, resp.Content)
				})
			}
		})
	}
}

func TestStreamTerminalSafeCompletionAndToolHistory(t *testing.T) {
	for _, reason := range []string{"stop", "length", "content_filter", "tool_calls"} {
		t.Run(reason, func(t *testing.T) {
			first := types.StreamResponse{
				ResponseType: types.ResponseTypeAnswer, Content: "  ok <th<think>inner</think>ink>private",
				Done: true, FinishReason: reason,
			}
			model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{first}}}}
			e := newTestEngine(t, model)
			e.toolRegistry = agenttools.NewToolRegistry()
			tool := newCountingTool("projection_tool")
			wantBody, wantFinal := "  ok ", "  ok "
			if reason == "tool_calls" {
				first.ToolCalls = []types.LLMToolCall{{
					ID: "call-safe", Type: "function",
					Function: types.FunctionCall{Name: tool.Name(), Arguments: "{}"},
				}}
				model.responses[0].chunks[0] = first
				model.responses = append(model.responses, mockResponse{chunks: []types.StreamResponse{{
					ResponseType: types.ResponseTypeAnswer, Content: "finished", Done: true, FinishReason: "stop",
				}}})
				e.toolRegistry.RegisterTool(tool)
				wantBody, wantFinal = "  ok finished", "finished"
			}

			var published strings.Builder
			var completion event.AgentCompleteData
			done := 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				data := evt.Data.(event.AgentFinalAnswerData)
				published.WriteString(data.Content)
				if data.Done {
					done++
				}
				return nil
			})
			e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
				completion = evt.Data.(event.AgentCompleteData)
				return nil
			})
			state, err := e.Execute(t.Context(), "s", "m", "question", nil)
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Equal(t, wantBody, published.String())
			require.Equal(t, wantFinal, state.FinalAnswer)
			require.Equal(t, wantFinal, completion.FinalAnswer)
			require.Equal(t, 1, done)
			steps, ok := completion.AgentSteps.([]types.AgentStep)
			require.True(t, ok)
			require.NotEmpty(t, steps)
			require.Equal(t, "  ok ", steps[0].Thought)
			if reason == "tool_calls" {
				require.Equal(t, 1, tool.calls)
				require.Len(t, model.calls, 2)
				var preambles []string
				for _, msg := range model.calls[1] {
					if msg.Role == "assistant" && len(msg.ToolCalls) != 0 {
						preambles = append(preambles, msg.Content)
					}
				}
				require.Equal(t, []string{"  ok "}, preambles)
			}
		})
	}
}
