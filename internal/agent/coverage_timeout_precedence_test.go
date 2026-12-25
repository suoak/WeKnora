package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestClassifyExecutionFailureCoveragePrecedence(t *testing.T) {
	ctx := context.Background()
	timeoutErr := access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
	cases := []struct {
		name       string
		err        error
		wantCode   string
		wantStop   string
		wantOrigin string
	}{
		{
			name: "strict coverage timeout", err: timeoutErr,
			wantCode: "coverage_timeout", wantStop: "coverage_timeout", wantOrigin: "web_search_budget",
		},
		{
			name:     "forbidden joined with coverage timeout keeps access_denied",
			err:      errors.Join(access.ErrForbidden, timeoutErr),
			wantCode: "access_denied", wantStop: "access_denied", wantOrigin: "none",
		},
		{
			name:     "unauthorized joined with coverage timeout keeps access_denied",
			err:      errors.Join(access.ErrUnauthorized, timeoutErr),
			wantCode: "access_denied", wantStop: "access_denied", wantOrigin: "none",
		},
		{
			name:     "forbidden alone stays access_denied",
			err:      access.ErrForbidden,
			wantCode: "access_denied", wantStop: "access_denied", wantOrigin: "none",
		},
		{
			name:     "non-timeout incomplete coverage stays access_denied",
			err:      access.ErrWebKnowledgeCoverageIncomplete,
			wantCode: "access_denied", wantStop: "access_denied", wantOrigin: "none",
		},
		{
			name:     "plain incomplete coverage joined with timeout keeps access_denied",
			err:      errors.Join(access.ErrWebKnowledgeCoverageIncomplete, timeoutErr),
			wantCode: "access_denied", wantStop: "access_denied", wantOrigin: "none",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			terminal := classifyExecutionFailure(ctx, &types.AgentState{}, tc.err)
			require.NotNil(t, terminal)
			require.Equal(t, tc.wantCode, terminal.Code)
			require.Equal(t, tc.wantStop, terminal.StopReason)
			require.Equal(t, tc.wantOrigin, terminal.DeadlineOrigin)
		})
	}
}

func TestLifecycleFailureProtectsCoverageTimeoutFields(t *testing.T) {
	start := time.Now().Add(-10 * time.Second)
	engine := newTestEngine(t, &mockChat{})
	engine.now = func() time.Time { return start.Add(5 * time.Second) }
	guards := &loopGuards{}
	guards.retrieval.started = start
	guards.retrieval.parentDeadline = start.Add(-time.Second) // expired parent origin
	guards.retrieval.stopReason = retrievalStopCallLimit
	guards.retrieval.accessDenied = access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)

	failure := engine.lifecycleFailure(context.Background(), &types.AgentState{}, guards,
		context.Canceled, start)
	require.NotNil(t, failure)
	require.Equal(t, "coverage_timeout", failure.Code)
	require.Equal(t, "coverage_timeout", failure.StopReason)
	require.Equal(t, "web_search_budget", failure.DeadlineOrigin,
		"coverage_timeout stop reason and deadline origin must not be overwritten by other guards")
}

func TestLifecycleFailureNonTimeoutDenialWinsOverCoverageTimeoutGuard(t *testing.T) {
	start := time.Now().Add(-10 * time.Second)
	engine := newTestEngine(t, &mockChat{})
	engine.now = func() time.Time { return start.Add(5 * time.Second) }
	guards := &loopGuards{}
	guards.retrieval.started = start
	guards.retrieval.parentDeadline = start.Add(-time.Second)
	guards.retrieval.accessDenied = access.ErrForbidden

	failure := engine.lifecycleFailure(context.Background(), &types.AgentState{}, guards,
		access.ErrForbidden, start)
	require.NotNil(t, failure)
	require.NotEqual(t, "coverage_timeout", failure.Code,
		"a real authorization denial must not be reported as coverage_timeout")
	require.Equal(t, "access_denied", failure.Code)
	require.Equal(t, "access_denied", failure.StopReason)
}
