package types

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestU1R1BoundCutIsDetachedAndSurvivesDerivedContexts(t *testing.T) {
	s := &AgentUsageSettlement{
		SessionID: "s",
		MessageID: "m",
		RequestID: "raw\tID",
		TurnID:    1,
		Partial:   true,
		Usage: &TokenUsage{
			TotalTokens: 7,
		},
	}
	ctx := WithBoundFailureUsageCut(context.Background(), s)
	s.Usage.TotalTokens = 999
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	got, ok := BoundFailureUsageCut(ctx)
	require.True(t, ok)
	require.Equal(t, 7, got.Usage.TotalTokens)
	got.Usage.TotalTokens = 333
	again, _ := BoundFailureUsageCut(ctx)
	require.Equal(t, 7, again.Usage.TotalTokens)
	require.True(t, again.Matches("s", "m", "raw\tID"))
	require.False(t, again.Matches("", "m", "raw\tID"))
	require.False(t, (&AgentUsageSettlement{RequestID: "r", TurnID: 1}).Matches("", "", "r"))
	// A serialized request object is not the package-private context key.
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"boundFailureUsageKey":{"TurnID":1}}`), &body))
	type requestKey string
	untrusted := context.WithValue(context.Background(), requestKey("boundFailureUsageKey"), body)
	_, ok = BoundFailureUsageCut(untrusted)
	require.False(t, ok)
	nilCut, present := BoundFailureUsageCut(WithBoundFailureUsageCut(ctx, nil))
	require.True(t, present)
	require.Nil(t, nilCut)
}
