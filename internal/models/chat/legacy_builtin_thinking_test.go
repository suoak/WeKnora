package chat

import (
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/models"
	"github.com/Tencent/WeKnora/internal/models/api"
	modelruntime "github.com/Tencent/WeKnora/internal/models/runtime"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestLegacyBuiltinThinkingDefaultEligibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		model    string
		provider string
		extra    map[string]string
		spec     *types.ModelSpecOverride
		want     bool
	}{
		{name: "default generic GLM", model: "glm-5.3", provider: "generic", want: true},
		{
			name: "selected alias resolves to GLM", model: "selected-alias", provider: "generic",
			extra: map[string]string{models.ExtraRemoteModelName: "glm-5.3"}, want: true,
		},
		{
			name: "selected alias resolves away from GLM", model: "glm-5.3", provider: "generic",
			extra: map[string]string{models.ExtraRemoteModelName: "deepseek-v4.1-flash"},
		},
		{
			name: "DeepSeek unchanged", model: "deepseek-v4.1-flash", provider: "generic",
			extra: map[string]string{models.ExtraThinkingControl: "thinking_type"},
		},
		{name: "other model", model: "another-model", provider: "generic"},
		{name: "other provider", model: "glm-5.3", provider: "openai"},
		{
			name: "explicit same format", model: "glm-5.3", provider: "generic",
			extra: map[string]string{models.ExtraThinkingControl: "chat_template_kwargs"},
		},
		{
			name: "explicit different format", model: "glm-5.3", provider: "generic",
			extra: map[string]string{models.ExtraThinkingControl: "thinking_type"},
		},
		{
			name: "explicit spec format", model: "glm-5.3", provider: "generic",
			spec: &types.ModelSpecOverride{Compat: map[string]any{"thinking_format": "chat_template_kwargs"}},
		},
		{
			name: "explicit level override", model: "glm-5.3", provider: "generic",
			spec: &types.ModelSpecOverride{ThinkingLevels: map[string]*string{"off": nil}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := &ChatConfig{ModelName: tc.model, Provider: tc.provider, ExtraConfig: tc.extra, Spec: tc.spec}
			resolved, err := modelruntime.New().Resolve(modelruntime.Ref{
				Model: config.ModelName, Provider: config.Provider, Extra: config.ExtraConfig, Override: config.Spec,
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, allowLegacyBuiltinThinkingDefault(config, resolved))
		})
	}
}

func TestLegacyBuiltinThinkingIntentParticipatesInRequestIdentity(t *testing.T) {
	off := false
	before := api.Options{Thinking: &off}
	after := before
	after.LegacyBuiltinThinkingDefault = true
	a, err := json.Marshal(before)
	require.NoError(t, err)
	b, err := json.Marshal(after)
	require.NoError(t, err)
	require.NotEqual(t, string(a), string(b), "paid-call request identities must distinguish the wire policy")
	require.NotContains(t, string(a), "legacy_builtin_thinking_default")
}
