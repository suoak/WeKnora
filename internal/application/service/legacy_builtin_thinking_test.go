package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/models"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

type legacyBuiltinUnusedTool struct {
	agenttools.BaseTool
	calls atomic.Int32
}

func (t *legacyBuiltinUnusedTool) Execute(context.Context, json.RawMessage) (*types.ToolResult, error) {
	t.calls.Add(1)
	return &types.ToolResult{Success: false, Error: "unexpected fixture tool call"}, nil
}

func TestLegacyBuiltinThinkingRequestBoundary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		id            string
		builtin       bool
		thinking      *bool
		agentEffort   string
		requestEffort string
		want          bool
	}{
		{
			name: "legacy builtin default", id: types.BuiltinSmartReasoningID, builtin: true,
			thinking: new(bool), want: true,
		},
		{
			name: "explicit request off", id: types.BuiltinSmartReasoningID, builtin: true,
			thinking: new(bool), requestEffort: "off",
		},
		{
			name: "explicit request auto", id: types.BuiltinSmartReasoningID, builtin: true,
			thinking: new(bool), requestEffort: "auto",
		},
		{
			name: "invalid explicit request", id: types.BuiltinSmartReasoningID, builtin: true,
			thinking: new(bool), requestEffort: "invalid",
		},
		{
			name: "agent explicit effort", id: types.BuiltinSmartReasoningID, builtin: true,
			thinking: new(bool), agentEffort: "off",
		},
		{name: "unset remains unset", id: types.BuiltinSmartReasoningID, builtin: true},
		{name: "custom agent", id: "custom-agent", thinking: new(bool)},
		{name: "builtin ID without builtin authority", id: types.BuiltinSmartReasoningID, thinking: new(bool)},
		{name: "other builtin", id: types.BuiltinDeepResearcherID, builtin: true, thinking: new(bool)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &types.QARequest{
				CustomAgent: &types.CustomAgent{
					ID: tc.id, IsBuiltin: tc.builtin,
					Config: types.CustomAgentConfig{Thinking: tc.thinking, ReasoningEffort: tc.agentEffort},
				},
				ReasoningEffort: tc.requestEffort,
			}
			require.Equal(t, tc.want, legacyBuiltinThinkingDefault(req))
		})
	}
	require.False(t, legacyBuiltinThinkingDefault(nil))
}

// Exercise buildAgentConfig, the actual selected-model factory, and public
// AgentEngine execution. The only HTTP server is this synthetic loopback relay.
func TestLegacyBuiltinGLMDefaultFirstAndSynthesisWire(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("127.0.0.1")
	t.Cleanup(utils.ResetSSRFWhitelistForTest)
	for _, phase := range []string{"first", "synthesis"} {
		for _, tc := range []struct {
			name         string
			model        string
			override     string
			agentEffort  string
			custom       bool
			manualFormat bool
			before       bool
			roundTrip    bool
			omit         bool
			fail         bool
		}{
			{name: "stored false no override", model: "glm-5.3", omit: true},
			{name: "untouched editor save no override", model: "glm-5.3", roundTrip: true, omit: true},
			{name: "legacy path red control", model: "glm-5.3", before: true, fail: true},
			{name: "explicit off preserved", model: "glm-5.3", override: "off", fail: true},
			{name: "explicit auto preserved", model: "glm-5.3", override: "auto"},
			{name: "agent effort preserved", model: "glm-5.3", agentEffort: "off", fail: true},
			{name: "custom agent preserved", model: "glm-5.3", custom: true, fail: true},
			{name: "manual model format preserved", model: "glm-5.3", manualFormat: true, fail: true},
			{name: "DeepSeek no manual auto unchanged", model: "deepseek-v4.1-flash"},
		} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				var calls atomic.Int32
				bodies := make(chan map[string]any, 2)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error("invalid synthetic request JSON")
						http.Error(w, "fixture request rejected", 400)
						return
					}
					bodies <- body
					kwargs, _ := body["chat_template_kwargs"].(map[string]any)
					if tc.model == "glm-5.3" && kwargs["enable_thinking"] == false {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":{"message":"synthetic explicit-off rejection"}}`))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " +
						"{\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture answer\"}," +
						"\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				}))
				defer server.Close()
				saved := &types.CustomAgent{ID: types.BuiltinSmartReasoningID, IsBuiltin: true}
				storedJSON := `{"thinking":false}`
				if tc.roundTrip {
					// Exact serialized editor result from AgentEditorModal.reasoning.test.ts.
					storedJSON = `{"thinking":false,"reasoning_effort":""}`
				}
				require.NoError(t, json.Unmarshal([]byte(storedJSON), &saved.Config))
				if tc.custom {
					saved.ID = "custom-agent"
					saved.IsBuiltin = false
				}
				saved.Config.ReasoningEffort = tc.agentEffort
				saved.EnsureDefaults()
				svc := newTagTargetSessionService()
				svc.webSearchProviderRepo = &sharedAgentWebSearchRepo{}
				req := &types.QARequest{
					Session:     &types.Session{ID: "synthetic", TenantID: 100},
					CustomAgent: saved, ReasoningEffort: tc.override,
				}
				cfg, err := svc.buildAgentConfig(tagTargetContext(), req, &types.Tenant{ID: 100}, 100)
				require.NoError(t, err)
				if tc.before {
					cfg.LegacyBuiltinThinkingDefault = false
				}
				extra := map[string]string{}
				if tc.manualFormat {
					extra[models.ExtraThinkingControl] = "chat_template_kwargs"
				}
				if tc.model == "deepseek-v4.1-flash" {
					extra[models.ExtraThinkingControl] = "thinking_type"
				}
				client, err := chat.NewRemoteChat(&chat.ChatConfig{
					Source:   types.ModelSourceRemote,
					Provider: "generic", ModelName: tc.model, ModelID: "actual-selected",
					APIKey:  "synthetic-loopback-only",
					BaseURL: server.URL + "/v1", ExtraConfig: extra,
				})
				require.NoError(t, err)
				require.Equal(t, tc.model, client.GetModelName())
				registry := agenttools.NewToolRegistry()
				tool := &legacyBuiltinUnusedTool{BaseTool: agenttools.NewBaseTool(
					"search_knowledge", "synthetic", json.RawMessage(`{"type":"object"}`))}
				registry.RegisterTool(tool)
				cfg.MaxIterations = 1
				if phase == "synthesis" {
					cfg.MaxIterations = 0
				}
				engine := agent.NewAgentEngine(cfg, client, registry, nil, nil, nil, "synthetic", "synthetic")
				require.NotNil(t, engine)
				ctx, cancel := context.WithTimeout(tagTargetContext(), 5*time.Second)
				defer cancel()
				state, err := engine.Execute(ctx, "synthetic", "synthetic", "synthetic", nil, nil)
				if tc.fail {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.True(t, state.IsComplete)
				}
				require.EqualValues(t, 1, calls.Load(), "no retry on the rejected or compatible request")
				require.Zero(t, tool.calls.Load())
				require.False(t, *saved.Config.Thinking)
				require.Equal(t, tc.agentEffort, saved.Config.ReasoningEffort)
				body := <-bodies
				require.Equal(t, tc.model, body["model"])
				require.NotContains(t, body, "legacy_builtin_thinking_default")
				if tc.omit {
					require.NotContains(t, body, "chat_template_kwargs")
					require.NotContains(t, body, "thinking")
				} else if tc.model == "deepseek-v4.1-flash" {
					require.Equal(t, map[string]any{"type": "disabled"}, body["thinking"])
				} else {
					require.Equal(t, map[string]any{"enable_thinking": tc.override == "auto"},
						body["chat_template_kwargs"])
				}
			})
		}
	}
}
