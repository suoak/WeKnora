package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestEvidenceRetryRequiresMeasuredStallOrInsufficientBudget(t *testing.T) {
	now := time.Now()
	e := &AgentEngine{now: func() time.Time { return now }}
	p := &retrievalProgress{started: now, seenCount: 1, budgets: retrievalBudgets{
		retrieve: 10 * time.Second, synthesis: 2 * time.Second, overall: 12 * time.Second,
	}}
	turn := &turnExecution{parent: context.Background(), state: &types.AgentState{}, retrieval: p}
	ctx := context.WithValue(context.Background(), turnExecutionKey{}, turn)
	for _, text := range []string{"HTTP 429", "server error 503", "connection reset by peer", "LLM stream stalled"} {
		require.False(t, e.evidenceNeedsSynthesis(ctx, errors.New(text), time.Second),
			"a string is not a measured stall")
	}
	require.True(t, e.evidenceNeedsSynthesis(ctx, fmt.Errorf("wrapped: %w", errLLMStreamStalled), time.Second))
	require.True(t, e.evidenceNeedsSynthesis(ctx, errors.New("HTTP 503"), 11*time.Second),
		"backoff crosses retrieval deadline")
	now = now.Add(9 * time.Second)
	require.True(t, e.evidenceNeedsSynthesis(ctx, errors.New("HTTP 429"), time.Second),
		"reserve the existing synthesis budget")
	p.seenCount = 0
	require.False(t, e.evidenceNeedsSynthesis(ctx, errLLMStreamStalled, time.Second),
		"no evidence is not a synthesis shortcut")
}
