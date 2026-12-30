package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

// Observe real protocol frames/options without replacing the request builder.
// afterStream simulates parent cancellation after a complete provider stream
// but before finalization commits its answer.
type synthesisWireChat interface {
	chat.Chat
}

type synthesisWireObserver struct {
	synthesisWireChat
	calls, reasoning atomic.Int32
	options          chan chat.ChatOptions
	afterStream      func()
}

func (m *synthesisWireObserver) ChatStream(
	ctx context.Context,
	msgs []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.calls.Add(1)
	m.options <- *opts
	upstream, err := m.synthesisWireChat.ChatStream(ctx, msgs, opts)
	if err != nil {
		return nil, err
	}
	output := make(chan types.StreamResponse)
	go func() {
		defer close(output)
		for chunk := range upstream {
			if chunk.ResponseType == types.ResponseTypeThinking && chunk.Content != "" {
				m.reasoning.Add(1)
			}
			output <- chunk
		}
		if m.afterStream != nil {
			m.afterStream()
		}
	}()
	return output, nil
}

// Keep this serial: ResetSSRFWhitelistForTest resets a process-wide sync.Once.
// A cached deny must not prevent the wire fixture, and its loopback allowance
// must not escape the completed subtest back into the prior ENV policy.
func TestFinalSynthesisThinkingWireSSRFIsolation(t *testing.T) {
	// Register reset before Setenv so LIFO cleanup restores ENV before resetting
	// its lazy cache, including when an assertion fails.
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	t.Setenv("SSRF_WHITELIST", "10.11.12.13")
	t.Setenv("SSRF_WHITELIST_EXTRA", "10.21.22.23")
	t.Setenv("SSRF_DNS_WHITELIST_ONLY", "false")
	utils.ResetSSRFWhitelistForTest()
	assertPriorPolicy := func() {
		t.Helper()
		require.Error(t,
			utils.ValidateURLForSSRF("http://127.0.0.1/v1/chat/completions"),
			"loopback must stay denied outside its fixture")
		require.NoError(t, utils.ValidateURLForSSRF("http://10.11.12.13"), "restore the prior ENV policy")
		require.NoError(t, utils.ValidateURLForSSRF("http://10.21.22.23"), "preserve the prior EXTRA policy")
	}
	assertPriorPolicy() // Warm sync.Once with a policy that denies loopback.
	t.Run("wire_after_cached_deny", TestFinalSynthesisThinkingWireContract)
	assertPriorPolicy() // Subtest cleanup must have discarded allow/cache state.
}

func TestFinalSynthesisThinkingWireContract(t *testing.T) {
	// Match Agent loopback tests: discard the runtime override and cached URLs.
	// Serial fixture; subtests close their HTTP streams before this cleanup runs.
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	boolPtr := func(v bool) *bool { return &v }
	for _, tc := range []struct {
		name        string
		thinking    *bool
		effort      string
		eligible    bool
		legacy      bool
		wantEnabled *bool
		wantEffort  string
		cancelAt    string
	}{
		{name: "unset", wantEnabled: boolPtr(false)},
		{name: "explicit_false", thinking: boolPtr(false), wantEnabled: boolPtr(false)},
		{name: "explicit_true", thinking: boolPtr(true), wantEnabled: boolPtr(false)},
		{name: "off", effort: "off", wantEnabled: boolPtr(false)},
		{name: "graded", effort: "high", wantEnabled: boolPtr(false)},
		{name: "off_over_true", thinking: boolPtr(true), effort: "off", wantEnabled: boolPtr(false)},
		{
			name:        "graded_over_false",
			thinking:    boolPtr(false),
			effort:      "high",
			wantEnabled: boolPtr(false),
		},
		{
			name:        "invalid_effort_falls_back",
			thinking:    boolPtr(false),
			effort:      "not-a-level",
			wantEnabled: boolPtr(false),
		},
		{
			name:        "ineligible_legacy_default_stays_off",
			thinking:    boolPtr(false),
			legacy:      true,
			wantEnabled: boolPtr(false),
		},
		{name: "eligible_unset_keeps_unset", eligible: true},
		{
			name:        "eligible_explicit_false_sends_off",
			thinking:    boolPtr(false),
			eligible:    true,
			wantEnabled: boolPtr(false),
		},
		{
			name:        "eligible_explicit_true_enables",
			thinking:    boolPtr(true),
			eligible:    true,
			wantEnabled: boolPtr(true),
		},
		{name: "eligible_auto_preserved", effort: "auto", eligible: true, wantEnabled: boolPtr(true)},
		{
			name:        "eligible_graded_preserved",
			effort:      "high",
			eligible:    true,
			wantEnabled: boolPtr(true),
			wantEffort:  "high",
		},
		{
			name:     "eligible_legacy_default_omits",
			thinking: boolPtr(false),
			eligible: true,
			legacy:   true,
		},
		{
			name:        "eligible_explicit_off_stays_off",
			effort:      "off",
			eligible:    true,
			wantEnabled: boolPtr(false),
		},
		{
			name:        "eligible_graded_over_false_preserved",
			thinking:    boolPtr(false),
			effort:      "high",
			eligible:    true,
			wantEnabled: boolPtr(true),
			wantEffort:  "high",
		},
		{
			name:        "eligible_invalid_effort_uses_thinking_false",
			thinking:    boolPtr(false),
			effort:      "not-a-level",
			eligible:    true,
			wantEnabled: boolPtr(false),
		},
		{
			name:        "parent_cancel_before_commit",
			thinking:    boolPtr(false),
			wantEnabled: boolPtr(false),
			cancelAt:    "before_commit",
		},
		{
			name:        "cancel_after_done_keeps_success",
			thinking:    boolPtr(false),
			wantEnabled: boolPtr(false),
			cancelAt:    "after_done",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]any, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					t.Errorf("unexpected path %s", r.URL.Path)
					http.Error(w, "path", 400)
					return
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("loopback must not send credentials")
					http.Error(w, "auth", 400)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("request JSON: %v", err)
					http.Error(w, "json", 400)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				// Deliberately return reasoning even when the wire asks for off.
				// This tests consumption/accounting, not a claim of remote compliance.
				if _, err := fmt.Fprint(w,
					"data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
						"{\"index\":0,\"delta\":{\"reasoning_content\":\"synthetic reasoni"+
						"ng despite off\"},\"finish_reason\":null}]}\n\n"); err != nil {
					t.Errorf("write synthetic SSE: %v", err)
					return
				}
				if _, err := fmt.Fprint(w,
					"data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
						"{\"index\":0,\"delta\":{\"content\":\"verified answer\"},\"finish"+
						"_reason\":null}]}\n\n"); err != nil {
					t.Errorf("write synthetic SSE: %v", err)
					return
				}
				if _, err := fmt.Fprint(w,
					"data: {\"id\":\"local-only\",\"model\":\"loopback\",\"choices\":["+
						"{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":"+
						"{\"prompt_tokens\":3,\"completion_tokens\":9,\"total_tokens\":12,"+
						"\"completion_tokens_details\":{\"reasoning_tokens\":2}}}\n\ndata:"+
						" [DONE]\n\n"); err != nil {
					t.Errorf("write synthetic SSE: %v", err)
					return
				}
			}))
			defer server.Close()
			settings := api.DefaultOpenAICompletions()
			settings.MaxTokensField = "max_tokens"
			settings.ThinkingFormat = api.ThinkingFormatChatTemplateKwargs
			settings.ThinkingAlwaysSend = false
			settings.SupportsReasoningEffort = true
			// No credentials, provider factory/config mutation, or external host.
			client := openaicompletions.New(openaicompletions.Config{
				Endpoint: api.Endpoint{
					BaseURL: server.URL + "/v1",
					Model:   "loopback",
					Auth:    api.NoAuth(),
					Client:  server.Client(),
				},

				Settings:                          settings,
				AllowLegacyBuiltinThinkingDefault: tc.eligible,
			})
			parent, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			observer := &synthesisWireObserver{synthesisWireChat: client, options: make(chan chat.ChatOptions, 2)}
			if tc.cancelAt == "before_commit" {
				observer.afterStream = cancel
			}
			e := newTestEngine(t, observer)
			e.config.MaxIterations = 0 // Enter the actual max-iterations finalizer.
			e.config.Thinking = tc.thinking
			e.config.ReasoningEffort = tc.effort
			e.config.LegacyBuiltinThinkingDefault = tc.legacy
			done, settlements, settledUsage := 0, 0, 0
			var settledFailure *types.MessageExecutionTerminal
			var emitted string
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				d := evt.Data.(event.AgentFinalAnswerData)
				emitted += d.Content
				if d.Done {
					done++
					if tc.cancelAt == "after_done" {
						cancel()
					}
				}
				return nil
			})
			e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
				settlements++
				complete := evt.Data.(event.AgentCompleteData)
				settledUsage = complete.Usage.(*types.TokenUsage).TotalTokens
				settledFailure = complete.Failure
				return nil
			})
			s, err := e.executeLoop(parent,
				&types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}},
				"q",
				emptyMessages(),
				nil,
				"s",
				"m")
			if tc.cancelAt == "before_commit" {
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Zero(t, done)
				require.NotNil(t, settledFailure, "parent cancellation carries safe failure terminal")
				require.Equal(t, "cancelled", settledFailure.Code)
				require.Equal(t, "parent_cancelled", settledFailure.StopReason)
				require.Equal(t, "parent", settledFailure.DeadlineOrigin)
				require.NotNil(t, settledFailure.Usage)
				require.Equal(t, 17, settledFailure.Usage.TotalTokens)
			} else {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, "verified answer", s.FinalAnswer)
				require.Equal(t, 1, done)
				require.Nil(t, settledFailure, "successful completion never carries a failure terminal")
			}
			require.EqualValues(t, 1, observer.calls.Load(), "one physical forced-synthesis call")
			require.Equal(t, 1, settlements)
			require.Equal(t, 17, s.TurnUsage.TotalTokens)
			require.Equal(t, 17, settledUsage, "reported reasoning is already inside completion/total")
			require.Positive(t, observer.reasoning.Load(), "off on the request does not prove the peer obeyed")
			require.NotContains(t, emitted, "synthetic reasoning")
			opts := <-observer.options
			require.Equal(t, "none", opts.ToolChoice)
			require.Empty(t, opts.Tools)
			require.NotNil(t, opts.Thinking, "final synthesis defaults to explicit thinking off")
			require.False(t, *opts.Thinking)
			require.Equal(t, api.ReasoningOff, opts.ReasoningEffort)
			require.False(t, opts.LegacyBuiltinThinkingDefault,
				"main options never carry the legacy flag")
			require.NotNil(t, opts.FinalSynthesisPreferences)
			preferences := opts.FinalSynthesisPreferences
			if tc.thinking == nil {
				require.Nil(t, preferences.Thinking)
			} else {
				require.NotNil(t, preferences.Thinking)
				require.Equal(t, *tc.thinking, *preferences.Thinking)
			}
			require.Equal(t, api.SanitizeReasoningEffort(context.Background(), tc.effort, "test"),
				preferences.ReasoningEffort)
			require.Equal(t, tc.legacy, preferences.LegacyBuiltinThinkingDefault)
			require.Equal(t, tc.thinking, e.config.Thinking, "do not mutate user selection")
			require.Equal(t, tc.effort, e.config.ReasoningEffort)
			require.Equal(t, tc.legacy, e.config.LegacyBuiltinThinkingDefault)
			body := <-requests
			require.Equal(t, float64(4096), body["max_tokens"], "default output budget stays unchanged")
			require.NotContains(t, body, "tools")
			require.NotContains(t, body, "final_synthesis_preferences")
			require.NotContains(t, body, "legacy_builtin_thinking_default")
			// Existing builder omits tool_choice when no tools are supplied.
			if choice, ok := body["tool_choice"]; ok {
				require.Equal(t, "none", choice)
			}
			if tc.wantEnabled == nil {
				require.NotContains(t, body, "chat_template_kwargs")
				require.NotContains(t, body, "thinking")
			} else {
				kwargs, ok := body["chat_template_kwargs"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, *tc.wantEnabled, kwargs["enable_thinking"])
			}
			if tc.wantEffort == "" {
				require.NotContains(t, body, "reasoning_effort")
			} else {
				require.Equal(t, tc.wantEffort, body["reasoning_effort"])
			}
			require.Empty(t, requests, "no retry or second synthesis")
		})
	}
}
