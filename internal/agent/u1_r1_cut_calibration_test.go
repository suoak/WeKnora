package agent

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestU1R1CutPreservesScaleAndNormalizesOnce(t *testing.T) {
	for _, tokens := range []int{0, 7} {
		state := &types.AgentState{TurnUsage: types.TokenUsage{ContextTokenScale: 0.7}}
		ctx := context.WithValue(context.Background(), types.RequestIDContextKey, "r")
		turn := &turnExecution{state: state, usage: newExecutionUsage(ctx, "s", "m", state.TurnUsage)}
		c, err := turn.usage.Begin()
		require.NoError(t, err)
		if tokens > 0 {
			c.ObserveLegacy(ctx, types.TokenUsage{PromptTokens: tokens}, true)
		}
		turn.cutUsage()
		require.Equal(t, 0.7, state.UsageSettlement.Usage.ContextTokenScale)
		require.Equal(t, tokens, state.TurnUsage.TotalTokens)
		require.Equal(t, tokens, state.UsageSettlement.Usage.TotalTokens)
		require.Equal(t, tokens == 0, state.UsageSettlement.Partial)
	}
	var c *api.UsageCall
	id, attempt := c.Identity()
	require.Zero(t, id.TurnID)
	require.Zero(t, attempt)
	require.Zero(t, c.Snapshot().Version)
	c = &api.UsageCall{}
	_, attempt = c.Identity()
	require.Zero(t, attempt)
	require.Zero(t, c.Snapshot().Version)
	c.ObserveLegacy(context.Background(), types.TokenUsage{TotalTokens: 1}, true)
}
