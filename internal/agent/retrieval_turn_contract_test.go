package agent

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestTurnRegressionParentCancelDuringForcedSynthesisMustNotComplete(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := &mockChat{responses: []mockResponse{
		retrievalToolResponse("call-1", "search_knowledge", `{"query":"q"}`),
		plainAnswerResponse("answer delivered after parent cancel"),
	}}
	model := &delayedChat{inner: inner, run: func(call int) {
		if call == 1 {
			cancel()
		}
	}}
	e, _ := retrievalEngineWithModels(t, model)
	e.config.MaxIterations = 1
	done, complete := 0, 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, _ event.Event) error { complete++; return nil })
	s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("parent=%v err=%v IsComplete=%v final=%q done=%d settlement=%d calls=%d",
		parent.Err(),
		err,
		s.IsComplete,
		s.FinalAnswer,
		done,
		complete,
		inner.callCount)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Zero(t, done)
	require.Equal(t, 1, complete)
}

func TestTurnRegressionErrorFrameUsageSettlesNormalTurn(t *testing.T) {
	m := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{{
		ResponseType: types.ResponseTypeError,
		Content:      "nonretryable rejected",
		Done:         true,
		Usage:        &types.TokenUsage{TotalTokens: 9},
	}}}}}
	e := newTestEngine(t, m)
	state := &types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}}
	var settled *types.TokenUsage
	e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		settled, _ = evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage)
		return nil
	})
	s, err := e.executeLoop(context.Background(), state, "q", emptyMessages(), nil, "s", "m")
	t.Logf("err=%v usage=%d settled=%+v calls=%d", err, s.TurnUsage.TotalTokens, settled, m.callCount)
	require.Error(t, err)
	require.Equal(t, 14, s.TurnUsage.TotalTokens)
	require.Equal(t, 14, settled.TotalTokens)
}

type turnRegressionFallbackChat struct {
	*mockChat
	calls, forced int
}

func (m *turnRegressionFallbackChat) ChatStream(ctx context.Context,
	msgs []chat.Message,
	opts *chat.ChatOptions) (<-chan types.StreamResponse,
	error,
) {
	n := m.calls
	m.calls++
	if opts != nil && opts.ToolChoice == "none" {
		m.forced++
	}
	if n == 0 {
		return m.mockChat.ChatStream(ctx, msgs, opts)
	}
	ch := make(chan types.StreamResponse, 1)
	if n == 1 {
		ch <- types.StreamResponse{ResponseType: types.ResponseTypeError, Content: "nonretryable rejected", Done: true}
		close(ch)
		return ch, nil
	}
	if n == 2 {
		go func() {
			defer close(ch)
			ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "partial first synthesis"}
			<-ctx.Done()
		}()
		return ch, nil
	}
	ch <- types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Content:      "second forced synthesis",
		Done:         true,
		FinishReason: "stop",
	}
	close(ch)
	return ch, nil
}

func TestTurnRegressionErrorRecoveryAndBudgetShareOneForcedSynthesis(t *testing.T) {
	m := &turnRegressionFallbackChat{mockChat: &mockChat{responses: []mockResponse{retrievalToolResponse("c1",
		"search_knowledge",
		`{"query":"q"}`)}}}
	e, _ := retrievalEngineWithModels(t, m)
	e.now = nil
	e.retrievalBudgets = retrievalBudgets{
		retrieve:  100 * time.Millisecond,
		synthesis: 500 * time.Millisecond,
		overall:   time.Second,
	}
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	t.Logf("err=%v complete=%v final=%q physical=%d forced=%d", err, s.IsComplete, s.FinalAnswer, m.calls, m.forced)
	require.LessOrEqual(t, m.forced, 1, "error fallback and budget synthesis must share the one-attempt guard")
	require.Equal(t, 3, m.calls)
	require.Equal(t, 1, m.forced)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
}

func usageResponse(r mockResponse, tokens int) mockResponse {
	r.chunks[len(r.chunks)-1].Usage = &types.TokenUsage{TotalTokens: tokens}
	return r
}

func TestTurnPhysicalUsageAcrossEntrypoints(t *testing.T) {
	tool := func() mockResponse {
		return usageResponse(retrievalToolResponse("c1", "search_knowledge", `{"query":"q"}`), 2)
	}
	failure := func(text string, tokens int) mockResponse {
		return mockResponse{chunks: []types.StreamResponse{{
			ResponseType: types.ResponseTypeError,
			Content:      text,
			Usage:        &types.TokenUsage{TotalTokens: tokens},
		}}}
	}
	answer := func() mockResponse { return usageResponse(plainAnswerResponse("valid answer"), 11) }
	for _, tc := range []struct {
		name               string
		responses          []mockResponse
		max, total, forced int
		failed             bool
	}{
		{"natural", []mockResponse{answer()}, 5, 11, 0, false},
		{"max_iterations", []mockResponse{tool(), answer()}, 1, 13, 1, false},
		{"recovery", []mockResponse{tool(), failure("nonretryable rejected", 7), answer()}, 5, 20, 1, false},
		{
			"failed_recovery",
			[]mockResponse{
				tool(),
				failure("nonretryable rejected",
					7),
				failure("rejected synthesis",
					11),
			},
			5,
			20,
			1,
			true,
		},

		{
			"evidence_transient_retry_success",
			[]mockResponse{tool(), failure("server error 503", 3), answer()},
			5, 16, 0, false,
		},
		{
			"evidence_transient_failed_synthesis",
			[]mockResponse{
				tool(), failure("server error 503", 3),
				failure("nonretryable rejected", 7), failure("rejected synthesis", 11),
			},
			5, 23, 1, true,
		},
		{"evidence_429_retry_success", []mockResponse{tool(), failure("HTTP 429", 3), answer()}, 5, 16, 0, false},
		{"retry_then_success", []mockResponse{failure("server error 503", 7), answer()}, 5, 18, 0, false},
		{"overflow_retry", []mockResponse{failure("maximum context length exceeded", 7), answer()}, 5, 18, 0, false},
		{
			"retry_then_recovery",
			[]mockResponse{
				tool(),
				failure("server error 503",
					3),
				failure("nonretryable rejected",
					7),
				answer(),
			},
			5,
			23,
			1,
			false,
		},
	} {
		run := func(t *testing.T) {
			m := &mockChat{responses: tc.responses}
			e, _ := retrievalEngineWithModels(t, m)
			// Budget arithmetic, retry backoff and context deadlines share the bubble clock.
			e.now = time.Now
			e.config.MaxIterations = tc.max
			e.retrievalBudgets = retrievalBudgets{
				retrieve:  10 * time.Second,
				synthesis: time.Second,
				overall:   12 * time.Second,
			}
			done, settlements := 0, 0
			var settled int
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					done++
				}
				return nil
			})
			e.eventBus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
				settlements++
				settled = evt.Data.(event.AgentCompleteData).Usage.(*types.TokenUsage).TotalTokens
				return nil
			})
			s, err := e.executeLoop(context.Background(),
				&types.AgentState{TurnUsage: types.TokenUsage{TotalTokens: 5}},
				"q",
				emptyMessages(),
				nil,
				"s",
				"m")
			if tc.failed {
				require.Error(t, err)
				require.False(t, s.IsComplete)
				require.Zero(t, done)
			} else {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, 1, done)
			}
			require.Equal(t, tc.total+5, s.TurnUsage.TotalTokens)
			require.Equal(t, tc.total+5, settled)
			require.Equal(t, 1, settlements)
			require.Equal(t, len(tc.responses), m.callCount)
			forced := 0
			for _, opts := range m.opts {
				if opts != nil && opts.ToolChoice == "none" {
					forced++
				}
			}
			require.Equal(t, tc.forced, forced)
		}
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, run)
		})
	}
}

func TestTurnUsageCumulativeFramesSettleOnlyLatest(t *testing.T) {
	m := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
		{
			ResponseType: types.ResponseTypeAnswer,
			Content:      "answer",
			Done:         true,
			Usage:        &types.TokenUsage{TotalTokens: 3},
		},

		{ResponseType: types.ResponseTypeAnswer, Usage: &types.TokenUsage{TotalTokens: 9}},
	}}}}
	e := newTestEngine(t, m)
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, 9, s.TurnUsage.TotalTokens)
}

func TestTurnSynthesisAdmissionRetainsParentAndResets(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	s := &types.AgentState{}
	turn := &turnExecution{parent: parent, state: s}
	ctx := context.WithValue(parent, turnExecutionKey{}, turn)
	work, stop, err := turn.admitSynthesis(ctx, time.Now())
	require.NoError(t, err)
	defer stop()
	turn.finishSynthesis(errors.New("first attempt failed"))
	_, _, err = turn.admitSynthesis(ctx, time.Now())
	require.EqualError(t, err, "first attempt failed")
	cancel()
	require.ErrorIs(t, work.Err(), context.Canceled)
	_, _, err = turn.admitSynthesis(ctx, time.Now())
	require.ErrorIs(t, err, context.Canceled, "original parent overrides earlier synthesis failure")
	fresh := &turnExecution{parent: context.Background(), state: &types.AgentState{}}
	_, stop2, err := fresh.admitSynthesis(context.Background(), time.Now())
	require.NoError(t, err, "independent turn has its own admission")
	stop2()
}

type turnBoundaryChat struct {
	*mockChat
	before func(context.Context, int)
}

func (m *turnBoundaryChat) ChatStream(ctx context.Context,
	msgs []chat.Message,
	opts *chat.ChatOptions) (<-chan types.StreamResponse,
	error,
) {
	if m.before != nil {
		m.before(ctx, m.callCount)
	}
	return m.mockChat.ChatStream(ctx, msgs, opts)
}

func TestTurnForcedEntrypointsAdjudicateOriginalParent(t *testing.T) {
	for _, entry := range []string{
		"max_iterations",
		"error_recovery",
		"repeat_budget",
		"mixed_max_iterations",
		"mixed_error_recovery",
	} {
		for _, ending := range []string{"cancel", "parent_deadline", "completed_stage_deadline"} {
			if ending == "completed_stage_deadline" &&
				(entry == "mixed_max_iterations" || entry == "mixed_error_recovery") {
				continue
			}
			run := func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				var expire context.CancelFunc
				if ending == "parent_deadline" {
					parent, expire = context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer expire()
				}
				toolName := "search_knowledge"
				if entry == "mixed_max_iterations" || entry == "mixed_error_recovery" {
					toolName = "other_tool"
				}
				responses := []mockResponse{usageResponse(retrievalToolResponse("c1", toolName, `{"query":"q"}`), 2)}
				iterationLimit := 1
				if entry == "error_recovery" || entry == "mixed_error_recovery" {
					iterationLimit = 10
					responses = append(responses,
						mockResponse{chunks: []types.StreamResponse{{
							ResponseType: types.ResponseTypeError,
							Content:      "nonretryable rejected",
							Usage:        &types.TokenUsage{TotalTokens: 3},
						}}})
				}
				if entry == "repeat_budget" {
					iterationLimit = 10
					for i := 1; i < 6; i++ {
						responses = append(responses,
							usageResponse(retrievalToolResponse("repeat",
								toolName,
								`{"query":"q"}`),
								2))
					}
				}
				last := len(responses)
				responses = append(responses, usageResponse(plainAnswerResponse("legitimate completed answer"), 11))
				m := &turnBoundaryChat{mockChat: &mockChat{responses: responses}}
				m.before = func(ctx context.Context, call int) {
					if call != last {
						return
					}
					switch ending {
					case "cancel":
						cancel()
					case "parent_deadline":
						<-parent.Done()
					case "completed_stage_deadline":
						<-ctx.Done()
					}
				}
				e, _ := retrievalEngineWithModels(t, m)
				// Keep admission arithmetic and context timers on the same bubble clock.
				// The final-call hook, not host scheduling, chooses which boundary fires.
				e.now = time.Now
				e.config.MaxIterations = iterationLimit
				e.retrievalBudgets = retrievalBudgets{
					retrieve:  time.Second,
					synthesis: 20 * time.Millisecond,
					overall:   2 * time.Second,
				}
				e.toolRegistry.RegisterTool(newCountingTool("other_tool"))
				done, settled := 0, 0
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
					if evt.Data.(event.AgentFinalAnswerData).Done {
						done++
					}
					return nil
				})
				e.eventBus.On(event.EventAgentComplete,
					func(_ context.Context,
						_ event.Event,
					) error {
						settled++
						return nil
					})
				s, err := e.executeLoop(parent, &types.AgentState{}, "q", emptyMessages(), nil, "s", "m")
				if ending == "completed_stage_deadline" {
					require.NoError(t, err)
					require.True(t, s.IsComplete)
					require.Equal(t, 1, done)
					require.Equal(t, "legitimate completed answer", s.FinalAnswer)
				} else {
					require.ErrorIs(t, err, parent.Err())
					require.False(t, s.IsComplete)
					require.Empty(t, s.FinalAnswer)
					require.Zero(t, done)
				}
				require.Equal(t, last+1, m.callCount)
				require.Equal(t, 1, settled)
				forced := 0
				for _, opts := range m.opts {
					if opts.ToolChoice == "none" {
						forced++
					}
				}
				require.Equal(t, 1, forced)
				expected := 2 + 11
				if entry == "repeat_budget" {
					expected = 12 + 11
				}
				if entry == "error_recovery" || entry == "mixed_error_recovery" {
					expected += 3
				}
				require.Equal(t,
					expected,
					s.TurnUsage.TotalTokens,
					"completed physical call usage remains billable even after parent "+
						"cancellation")
			}
			t.Run(entry+"/"+ending, func(t *testing.T) {
				synctest.Test(t, run)
			})
		}
	}
}
