package agent

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryDisplayOriginsBoundsAmbiguousProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "before"},
		}
		for range ordinaryDisplayMaxEvents + 1 {
			frames = append(frames, types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "thought"})
		}
		frames = append(frames, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Content:      "after", Done: true, FinishReason: "stop",
		})
		model := &mockChat{responses: []mockResponse{{chunks: frames}}}
		e := newTestEngine(t, model)
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		var body strings.Builder
		thoughts := 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		e.eventBus.On(event.EventAgentThought, func(_ context.Context, ev event.Event) error {
			if ev.Data.(event.AgentThoughtData).Content != "" {
				thoughts++
			}
			return nil
		})
		_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		require.NoError(t, err)
		require.Equal(t, "firstbeforeafter", body.String())
		require.Equal(t, ordinaryDisplayMaxEvents+1, thoughts)
		require.Equal(t, 1, model.callCount)
		time.Sleep(time.Second)
		require.Equal(t, "firstbeforeafter", body.String())
		require.Equal(t, ordinaryDisplayMaxEvents+1, thoughts)
	})
}

func TestOrdinaryDisplayOriginsStopWhileProtocolUndecided(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, stop := context.WithCancel(t.Context())
		defer stop()
		ctx, window := ordinaryCoalesceContext(parent)
		defer window.Close()
		model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
		e := newTestEngine(t, model)
		var body strings.Builder
		thoughts := 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		e.eventBus.On(event.EventAgentThought, func(context.Context, event.Event) error { thoughts++; return nil })
		result := make(chan error, 1)
		go func() {
			_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
			result <- err
		}()
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"}
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "res://00"}
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeThinking, Content: "thought"}
		synctest.Wait()
		require.Equal(t, "first", body.String())
		require.Zero(t, thoughts)
		stop()
		require.ErrorIs(t, <-result, context.Canceled)
		time.Sleep(time.Second)
		require.Equal(t, "first", body.String())
		require.Zero(t, thoughts)
	})
}

func TestOrdinaryDisplayOriginsToolTerminalDoesNotWaitNextRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "before"},
			{ResponseType: types.ResponseTypeToolCall, Data: map[string]any{
				"tool_call_id": "read", "tool_name": "read_document",
			}},
			{
				ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "tool_calls",
				ToolCalls: []types.LLMToolCall{{ID: "read", Type: "function", Function: types.FunctionCall{
					Name: "read_document", Arguments: `{"id":"synthetic"}`,
				}}},
			},
		}
		e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		start := time.Now()
		var body strings.Builder
		tools := 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		e.eventBus.On(event.EventAgentToolCall, func(context.Context, event.Event) error { tools++; return nil })
		response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		require.NoError(t, err)
		require.Equal(t, "firstbefore", body.String())
		require.Len(t, response.ToolCalls, 1)
		require.Equal(t, 1, tools)
		require.Equal(t, start, time.Now(), "source parsing and display order cannot await a tool result")
	})
}

func TestOrdinaryDisplayOriginsRevocationPreventsDeferredDisplays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frames := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "before"},
			{ResponseType: types.ResponseTypeThinking, Content: "thought"},
			{ResponseType: types.ResponseTypeAnswer, Content: "after", Done: true, FinishReason: "stop"},
		}
		e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		var body strings.Builder
		calls, thoughts := 0, 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			calls++
			if calls > 1 {
				return access.ErrForbidden
			}
			body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		e.eventBus.On(event.EventAgentThought, func(context.Context, event.Event) error { thoughts++; return nil })
		response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Nil(t, response)
		require.Equal(t, "first", body.String())
		require.Equal(t, 2, calls)
		require.Zero(t, thoughts)
		time.Sleep(time.Second)
		require.Equal(t, 2, calls)
		require.Zero(t, thoughts)
	})
}
