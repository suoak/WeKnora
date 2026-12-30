package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestSynthesisBudgetDiagnosticsDistinguishEffectiveLimit(t *testing.T) {
	start := time.Unix(10000, 0)
	for _, tc := range []struct {
		name, limit                   string
		elapsed, parent, actualParent time.Duration
	}{
		{name: "own_window", limit: "synthesis", elapsed: 100 * time.Second},
		{name: "overall_remaining", limit: "overall", elapsed: 200 * time.Second},
		{name: "equal_overall_boundary", limit: "overall", elapsed: 180 * time.Second},
		{name: "recorded_parent", limit: "parent", elapsed: 100 * time.Second, parent: 130 * time.Second},
		{name: "actual_parent", limit: "parent", elapsed: 100 * time.Second, actualParent: 120 * time.Second},
		{
			name: "earlier_actual_parent", limit: "parent", elapsed: 100 * time.Second,
			parent: 150 * time.Second, actualParent: 120 * time.Second,
		},
		{
			name: "parent_ties_overall", limit: "parent", elapsed: 200 * time.Second,
			parent: 240 * time.Second, actualParent: 240 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &retrievalProgress{started: start}
			if tc.parent > 0 {
				p.parentDeadline = start.Add(tc.parent)
			}
			var parent time.Time
			if tc.actualParent > 0 {
				parent = start.Add(tc.actualParent)
			}
			now := start.Add(tc.elapsed)
			deadline := minDeadline(p.synthesisDeadline(now), parent)
			fields := p.synthesisBudgetFields(now, deadline, parent)
			require.Equal(t, tc.limit, fields["deadline_limit"])
			require.Equal(t, tc.elapsed.Milliseconds(), fields["retrieval_elapsed_ms"])
			require.Equal(t, deadline.Sub(now).Milliseconds(), fields["effective_remaining_ms"])
			require.EqualValues(t, 60000, fields["synthesis_budget_ms"])
			for key, value := range fields {
				if key != "deadline_limit" {
					require.IsType(t, int64(0), value, "metrics must contain only relative millisecond values")
				}
			}
			require.NotContains(t, fields, "query")
			require.NotContains(t, fields, "content")
		})
	}
}

func TestSynthesisBudgetPartialDeadlineCannotCommit(t *testing.T) {
	for _, limit := range []string{"synthesis", "overall", "parent"} {
		t.Run(limit, func(t *testing.T) {
			e := newTestEngine(t, &retrievalCancelClosingChat{&mockChat{}})
			p := &retrievalProgress{
				started: time.Now(),
				budgets: retrievalBudgets{
					retrieve: time.Second, synthesis: 50 * time.Millisecond, overall: 2 * time.Second,
				},
			}
			parent := context.Background()
			if limit == "overall" {
				p.started = p.started.Add(-1950 * time.Millisecond)
				p.budgets.synthesis = time.Second
			}
			if limit == "parent" {
				var cancel context.CancelFunc
				parent, cancel = context.WithTimeout(parent, 50*time.Millisecond)
				defer cancel()
				p.parentDeadline, _ = parent.Deadline()
				p.budgets.synthesis = time.Second
			}
			s := &types.AgentState{}
			turn := &turnExecution{parent: parent, state: s, retrieval: p}
			ctx := context.WithValue(parent, turnExecutionKey{}, turn)
			var answers []event.AgentFinalAnswerData
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				answers = append(answers, evt.Data.(event.AgentFinalAnswerData))
				return nil
			})
			err := e.streamFinalAnswerToEventBus(ctx, "synthetic", s, "s", emptyMessages())
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.False(t, s.IsComplete)
			require.Empty(t, s.FinalAnswer)
			require.Empty(t, s.KnowledgeRefs)
			body, done := terminalAnswerSnapshot(answers)
			require.Equal(t, "unvalidated partial", body)
			require.Zero(t, done, "a visible partial body cannot authorize successful completion")
		})
	}
}
