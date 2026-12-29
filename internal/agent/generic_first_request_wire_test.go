package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/models/chat"
	modelruntime "github.com/Tencent/WeKnora/internal/models/runtime"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

// Observe the real generic resolver and request builder on loopback only.
// The synthetic relay rejects only GLM's explicit off switch. This proves
// default propagation and non-retry behavior, not a production provider cause.
func TestGenericFirstRequestWireShape(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	runtime := modelruntime.New() // Independent builtins; no configured runtime mutation.
	for _, model := range []string{"glm-5.3", "deepseek-v4.1-flash"} {
		for _, mode := range []string{"unset", "off", "auto", "stored_off_auto", "stored_off_session_off"} {
			t.Run(model+"/"+mode, func(t *testing.T) {
				var calls atomic.Int32
				bodies := make(chan map[string]any, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					bodies <- body
					thinking, _ := body["chat_template_kwargs"].(map[string]any)
					if model == "glm-5.3" && thinking["enable_thinking"] == false {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":{"message":"synthetic invalid request",` +
							`"type":"invalid_request_error"}}`))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0," +
						"\"delta\":{\"content\":\"fixture answer\"}," +
						"\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				}))
				defer server.Close()
				var extra map[string]string
				if model == "deepseek-v4.1-flash" {
					// Reproduce the reported effective thinking-type route without
					// changing a persisted model or the shared runtime.
					extra = map[string]string{"thinking_control": "thinking_type"}
				}
				resolved, err := runtime.Resolve(modelruntime.Ref{
					Provider: "generic", Model: model, BaseURL: server.URL + "/v1", Extra: extra,
				})
				require.NoError(t, err)
				require.False(t, resolved.Cataloged)
				client := openaicompletions.New(openaicompletions.Config{
					Endpoint: api.Endpoint{
						BaseURL: server.URL + "/v1", Model: model, Auth: api.NoAuth(), Client: server.Client(),
					},
					Settings: resolved.OpenAICompletions, ThinkingLevels: resolved.ThinkingLevels,
					Reasoning: resolved.Spec.Reasoning,
				})
				e := newTestEngine(t, client)
				agent := &types.CustomAgent{}
				storedOff := mode == "stored_off_auto" || mode == "stored_off_session_off"
				if storedOff {
					require.NoError(t, json.Unmarshal([]byte(`{"thinking":false}`), &agent.Config))
				} else if mode != "unset" {
					enabled := mode == "auto"
					agent.Config.Thinking = &enabled
				}
				agent.EnsureDefaults()
				e.config.Thinking = agent.Config.Thinking
				if mode == "stored_off_auto" {
					e.config.ReasoningEffort = "auto"
				} else if mode == "stored_off_session_off" {
					e.config.ReasoningEffort = "off"
				}
				messages := emptyMessages()
				tools := []chat.Tool{{Type: "function", Function: chat.FunctionDef{
					Name: "search_knowledge", Parameters: json.RawMessage(`{"type":"object"}`),
				}}}
				state := &types.AgentState{}
				response, err := e.callLLMWithRetry(context.Background(), &messages, tools, state, "q", 0, "s")
				if model == "glm-5.3" && (mode == "off" || mode == "stored_off_session_off") {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.Equal(t, "fixture answer", response.Content)
				}
				require.Equal(t, int32(1), calls.Load(), "a startup 400 must not retry")
				require.False(t, state.IsComplete)
				if storedOff {
					require.NotNil(t, agent.Config.Thinking)
					require.False(t, *agent.Config.Thinking, "request recovery must not rewrite the stored agent")
					require.Empty(t, agent.Config.ReasoningEffort)
				}
				body := <-bodies
				require.Equal(t, model, body["model"])
				require.Equal(t, true, body["stream"])
				require.Len(t, body["tools"], 1)
				require.Contains(t, body, "max_tokens")
				require.NotContains(t, body, "max_completion_tokens")
				require.NotContains(t, body, "reasoning_effort")
				field := "chat_template_kwargs"
				if model == "deepseek-v4.1-flash" {
					field = "thinking"
				}
				if mode == "unset" {
					require.NotContains(t, body, field)
				} else if field == "thinking" {
					want := "disabled"
					if mode == "auto" || mode == "stored_off_auto" {
						want = "enabled"
					}
					require.Equal(t, map[string]any{"type": want}, body[field])
				} else {
					require.Equal(t, map[string]any{
						"enable_thinking": mode == "auto" || mode == "stored_off_auto",
					}, body[field])
				}
				t.Logf("provider=generic cataloged=false model=%s mode=%s thinking_field=%s calls=1",
					model, mode, field)
			})
		}
	}
}
