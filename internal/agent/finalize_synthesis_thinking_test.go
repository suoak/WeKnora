package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/models/chat"
	modelruntime "github.com/Tencent/WeKnora/internal/models/runtime"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

type synthesisDisabledChat struct {
	*mockChat
	finalOptions []chat.ChatOptions
}

func (m *synthesisDisabledChat) ChatStream(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if opts != nil && opts.ToolChoice == "none" {
		m.finalOptions = append(m.finalOptions, *opts)
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

// Every user configuration still selects the single tool-free synthesis.
// Only that final generation explicitly disables thinking, and no
// configuration is ever rewritten in place.
func TestFinalSynthesisDisablesThinkingAcrossConfigurations(t *testing.T) {
	trueValue, falseValue := true, false
	for _, tc := range []struct {
		name     string
		thinking *bool
		effort   string
		legacy   bool
	}{
		{name: "unset"},
		{name: "explicit_false", thinking: &falseValue},
		{name: "explicit_true", thinking: &trueValue},
		{name: "effort_off", effort: "off"},
		{name: "effort_high", effort: "high"},
		{name: "effort_over_true", thinking: &trueValue, effort: "high"},
		{name: "legacy_default", thinking: &falseValue, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &synthesisDisabledChat{mockChat: &mockChat{responses: []mockResponse{
				{chunks: []types.StreamResponse{
					{
						ResponseType: types.ResponseTypeAnswer, Content: "Final summary.",
						Done: true, FinishReason: "stop",
					},
				}},
			}}}
			engine := newTestEngine(t, model, withMaxIterations(8))
			engine.config.Thinking = tc.thinking
			engine.config.ReasoningEffort = tc.effort
			engine.config.LegacyBuiltinThinkingDefault = tc.legacy
			state := &types.AgentState{CurrentRound: 8}
			var answers []event.AgentFinalAnswerData
			engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
				return nil
			})
			_, err := engine.executeLoop(context.Background(), state, "Summarize",
				emptyMessages(), nil, "session", "message")
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Equal(t, "Final summary.", state.FinalAnswer)
			require.Equal(t, 1, model.callCount)
			require.Len(t, model.finalOptions, 1)
			finalOpts := model.finalOptions[0]
			require.Equal(t, "none", finalOpts.ToolChoice)
			require.Empty(t, finalOpts.Tools)
			require.NotNil(t, finalOpts.Thinking, "final synthesis explicitly disables thinking")
			require.False(t, *finalOpts.Thinking)
			require.Equal(t, api.ReasoningOff, finalOpts.ReasoningEffort)
			level, requested := finalOpts.Reasoning()
			require.True(t, requested)
			require.Equal(t, api.ReasoningOff, level)
			require.False(t, finalOpts.LegacyBuiltinThinkingDefault,
				"the legacy default flag must not suppress explicit off")
			require.Equal(t, tc.thinking, engine.config.Thinking, "user configuration stays unchanged")
			require.Equal(t, tc.effort, engine.config.ReasoningEffort)
			require.Equal(t, tc.legacy, engine.config.LegacyBuiltinThinkingDefault)
			body, done := terminalAnswerSnapshot(answers)
			require.Equal(t, "Final summary.", body)
			require.Equal(t, 1, done)
		})
	}
}

// DeepSeek uses the thinking-type wire dialect. A switchable model must receive
// thinking.type=disabled and must not receive an enabling reasoning_effort.
func TestFinalSynthesisDeepSeekThinkingTypeWire(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	trueValue := true
	for _, tc := range []struct {
		name     string
		model    string
		thinking *bool
		effort   string
	}{
		{name: "v4_pro_unset", model: "deepseek-v4-pro"},
		{name: "v4_pro_true", model: "deepseek-v4-pro", thinking: &trueValue},
		{name: "v4_pro_high", model: "deepseek-v4-pro", effort: "high"},
		{name: "flash_high", model: "deepseek-flash", effort: "high"},
		{name: "v41_flash_unset", model: "deepseek-v4.1-flash"},
		{name: "v41_flash_high", model: "deepseek-v4.1-flash", effort: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]any, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("request JSON: %v", err)
					http.Error(w, "json", 400)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
					"{\"index\":0,\"delta\":{\"content\":\"verified answer\"},\"finish_reason\":null}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
					"{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":"+
					"{\"prompt_tokens\":3,\"completion_tokens\":9,\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			rt := modelruntime.New()
			resolved, err := rt.Resolve(modelruntime.Ref{
				Provider: "deepseek", Model: tc.model, BaseURL: server.URL + "/v1",
			})
			require.NoError(t, err)
			require.Equal(t, api.ThinkingFormatThinkingType, resolved.OpenAICompletions.ThinkingFormat)
			client := openaicompletions.New(openaicompletions.Config{
				Endpoint: api.Endpoint{
					BaseURL: server.URL + "/v1", Model: tc.model, Auth: api.NoAuth(), Client: server.Client(),
				},
				Settings: resolved.OpenAICompletions, ThinkingLevels: resolved.ThinkingLevels,
				Reasoning: resolved.Spec.Reasoning,
			})
			observer := &synthesisWireObserver{synthesisWireChat: client, options: make(chan chat.ChatOptions, 2)}
			engine := newTestEngine(t, observer)
			engine.config.MaxIterations = 0
			engine.config.Thinking = tc.thinking
			engine.config.ReasoningEffort = tc.effort
			state := &types.AgentState{}
			_, err = engine.executeLoop(context.Background(), state, "q",
				emptyMessages(), nil, "session", "message")
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Equal(t, "verified answer", state.FinalAnswer)
			opts := <-observer.options
			require.NotNil(t, opts.Thinking)
			require.False(t, *opts.Thinking)
			require.Equal(t, api.ReasoningOff, opts.ReasoningEffort)
			require.Equal(t, tc.thinking, engine.config.Thinking)
			require.Equal(t, tc.effort, engine.config.ReasoningEffort)
			body := <-requests
			require.Equal(t, map[string]any{"type": "disabled"}, body["thinking"])
			require.NotContains(t, body, "reasoning_effort")
			require.NotContains(t, body, "tools")
			require.Equal(t, float64(4096), body["max_tokens"])
			require.Empty(t, requests)
		})
	}
}

// Always-on reasoning models cannot switch thinking off. The existing builder
// must keep omitting the unsupported switch without dropping the final
// synthesis request or failing it.
func TestFinalSynthesisDeepSeekAlwaysOnKeepsBuilderBehavior(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	requests := make(chan map[string]any, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("request JSON: %v", err)
			http.Error(w, "json", 400)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
			"{\"index\":0,\"delta\":{\"content\":\"reasoned answer\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
			"{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	rt := modelruntime.New()
	resolved, err := rt.Resolve(modelruntime.Ref{
		Provider: "deepseek", Model: "deepseek-reasoner", BaseURL: server.URL + "/v1",
	})
	require.NoError(t, err)
	require.False(t, resolved.ThinkingLevels.Supports(api.ReasoningOff))
	client := openaicompletions.New(openaicompletions.Config{
		Endpoint: api.Endpoint{
			BaseURL: server.URL + "/v1", Model: "deepseek-reasoner", Auth: api.NoAuth(), Client: server.Client(),
		},
		Settings: resolved.OpenAICompletions, ThinkingLevels: resolved.ThinkingLevels,
		Reasoning: resolved.Spec.Reasoning,
	})
	observer := &synthesisWireObserver{synthesisWireChat: client, options: make(chan chat.ChatOptions, 2)}
	engine := newTestEngine(t, observer)
	engine.config.MaxIterations = 0
	state := &types.AgentState{}
	_, err = engine.executeLoop(context.Background(), state, "q",
		emptyMessages(), nil, "session", "message")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "reasoned answer", state.FinalAnswer)
	body := <-requests
	require.NotContains(t, body, "thinking", "always-on models must not receive an unsupported off switch")
	require.NotContains(t, body, "reasoning_effort")
	require.Equal(t, float64(4096), body["max_tokens"])
}

// Ordinary retrieval rounds keep the configured thinking policy while the
// final tool-free synthesis explicitly disables it.
func TestOrdinaryRoundKeepsConfiguredThinkingPolicy(t *testing.T) {
	trueValue := true
	model := &synthesisDisabledChat{mockChat: &mockChat{responses: []mockResponse{
		plainAnswerResponse("ordinary answer"),
	}}}
	engine := newTestEngine(t, model)
	engine.config.Thinking = &trueValue
	engine.config.ReasoningEffort = "high"
	state := &types.AgentState{}
	_, err := engine.executeLoop(context.Background(), state, "q",
		emptyMessages(), nil, "session", "message")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 1, model.callCount)
	require.Len(t, model.finalOptions, 0, "no final tool-free synthesis ran")
	require.Len(t, model.opts, 1)
	require.NotNil(t, model.opts[0].Thinking)
	require.True(t, *model.opts[0].Thinking)
	require.Equal(t, api.ReasoningEffort("high"), model.opts[0].ReasoningEffort)
	require.Equal(t, "high", engine.config.ReasoningEffort)
	require.NotNil(t, engine.config.Thinking)
	require.True(t, *engine.config.Thinking)
}
