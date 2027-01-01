package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// These offsets are a scheduling counterexample using the sanitized QA720
// timing pattern, not a claim that uncorrelated production logs prove a tool
// payload, request identity, or revocation. Both tools in each batch finish.
var roundBudgetBatchEnds = []time.Duration{
	13637 * time.Millisecond, 32881 * time.Millisecond, 53254 * time.Millisecond,
	79300 * time.Millisecond, 110370 * time.Millisecond, 141949 * time.Millisecond,
	176548 * time.Millisecond,
}

type roundBudgetChat struct {
	*mockChat
	clock                      *virtualClock
	start                      time.Time
	ordinary, decisions, final int
	decisionMode               string
	decisionHook               func(context.Context)
	decisionAt, decisionEnd    time.Time
	finalAt, finalDeadline     time.Time
	finalOptions               chat.ChatOptions
	finalMessages              []chat.Message
	external, steered          bool
	creditAtDecision, sawSteer bool
	steerRead                  bool
	staleDecision              bool
	quickReplyAt               int
	lateDenial                 bool
	starts                     []time.Time
}

func (m *roundBudgetChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	reply := func(response mockResponse) (<-chan types.StreamResponse, error) {
		return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
	}
	if opts.ToolChoice == "none" {
		m.final++
		m.finalAt = m.clock.Now()
		m.finalDeadline, _ = ctx.Deadline()
		m.finalOptions = *opts
		m.finalMessages = append([]chat.Message(nil), messages...)
		m.clock.Advance(10 * time.Second)
		if m.decisionMode == "publication_denied" {
			// A Done-only response publishes after the authorized state commit.
			// Exercise denial on a real visible increment before that point.
			return reply(mockResponse{chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "verified live transcript "},
				{ResponseType: types.ResponseTypeAnswer, Content: "summary", Done: true, FinishReason: "stop"},
			}})
		}
		return reply(plainAnswerResponse("verified live transcript summary"))
	}
	for _, message := range messages {
		if !strings.Contains(message.Content, generationDecisionPrompt) {
			continue
		}
		m.decisions++
		m.decisionAt = m.clock.Now()
		m.decisionEnd, _ = ctx.Deadline()
		m.creditAtDecision = executionFromContext(ctx).retrieval.completeSearchEvidence
		if m.decisionHook != nil {
			m.decisionHook(ctx)
		}
		if m.decisionMode == "error" {
			return nil, errors.New("required-work decision failed")
		}
		if m.decisionMode == "late" {
			m.clock.Advance(m.decisionEnd.Sub(m.clock.Now()))
		} else {
			m.clock.Advance(28 * time.Second)
		}
		if strings.HasPrefix(m.decisionMode, "read") {
			return reply(retrievalToolResponse("decision-read", agenttools.ToolReadDocument, `{"id":"reserve-doc"}`))
		}
		return reply(plainAnswerResponse("GENERATION_READY"))
	}
	m.ordinary++
	m.starts = append(m.starts, m.clock.Now())
	if m.ordinary == m.quickReplyAt {
		return reply(plainAnswerResponse("ordinary answer within budget"))
	}
	if m.lateDenial && m.ordinary == 8 {
		return nil, access.ErrForbidden
	}
	if m.steered {
		progress := executionFromContext(ctx).retrieval
		m.staleDecision = m.staleDecision || progress.reserveDecisionDone || progress.reserveFollowupDone ||
			!progress.decisionDeadline.IsZero()
		for _, message := range messages {
			m.sawSteer = m.sawSteer || strings.Contains(message.Content, "new required document read")
		}
		if !m.steerRead {
			m.steerRead = true
			return reply(retrievalToolResponse("new-instruction-read", agenttools.ToolReadDocument,
				`{"id":"reserve-doc"}`))
		}
		return reply(plainAnswerResponse("new required work completed"))
	}
	if m.external && m.ordinary > len(roundBudgetBatchEnds) {
		if m.ordinary == len(roundBudgetBatchEnds)+1 {
			return reply(retrievalToolResponse("external", "call_mcp_tool", `{}`))
		}
		return reply(plainAnswerResponse("external work completed"))
	}
	if m.ordinary > len(roundBudgetBatchEnds) {
		// The old scheduler opens another ordinary request at 176.548s.
		m.clock.Advance(181304*time.Millisecond - m.clock.Now().Sub(m.start))
		return nil, context.DeadlineExceeded
	}
	response := retrievalToolResponse(fmt.Sprintf("batch-%d-a", m.ordinary), agenttools.ToolSearchKnowledge,
		fmt.Sprintf(`{"query":"lead-%d-a"}`, m.ordinary))
	second := retrievalToolResponse(fmt.Sprintf("batch-%d-b", m.ordinary), agenttools.ToolSearchKnowledge,
		fmt.Sprintf(`{"query":"lead-%d-b"}`, m.ordinary))
	if m.ordinary == 3 {
		second = retrievalToolResponse("mixed-required-read", agenttools.ToolReadDocument, `{"id":"reserve-doc"}`)
	}
	response.chunks[0].ToolCalls = append(response.chunks[0].ToolCalls, second.chunks[0].ToolCalls...)
	return reply(response)
}

func newRoundBudgetFixture(t *testing.T) (*AgentEngine, *roundBudgetChat, map[string]*resultSequenceTool) {
	t.Helper()
	clock := newVirtualClock()
	model := &roundBudgetChat{mockChat: &mockChat{}, clock: clock, start: clock.Now()}
	e := newTestEngine(t, model, withMaxIterations(30))
	e.now = clock.Now
	e.config.ParallelToolCalls = false
	search := newResultSequenceTool(agenttools.ToolSearchKnowledge, func(call int) map[string]any {
		data := requiredReadReserveSearch().Result.Data
		if call > 0 {
			row := data["results"].([]map[string]any)[0]
			row["chunk_id"], row["knowledge_id"] = fmt.Sprint("chunk-", call), fmt.Sprint("doc-", call)
		}
		return data
	})
	registered := registerGenerationDefaultTools(e, search)
	read := registered[agenttools.ToolReadDocument]
	read.dataFor = func(int) map[string]any { return requiredReadReserveRead().Result.Data }
	completed := 0
	finish := func(int) {
		completed++
		if completed%2 == 0 && completed/2 <= len(roundBudgetBatchEnds) {
			target := model.start.Add(roundBudgetBatchEnds[completed/2-1])
			clock.Advance(max(time.Duration(0), target.Sub(clock.Now())))
		}
	}
	search.onCall, read.onCall = finish, finish
	search.result = func(call int) (*types.ToolResult, error) {
		return &types.ToolResult{Success: true, Output: "verified search body", Data: search.dataFor(call)}, nil
	}
	read.result = func(call int) (*types.ToolResult, error) {
		return &types.ToolResult{Success: true, Output: "complete required detail", Data: read.dataFor(call)}, nil
	}
	return e, model, registered
}

func TestRoundBudgetQA720MixedBatchPreservesIndependentGeneration(t *testing.T) {
	e, model, registered := newRoundBudgetFixture(t)
	state, err := e.executeLoop(context.Background(), &types.AgentState{}, "summarize verified sources",
		emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, "verified live transcript summary", state.FinalAnswer)
	require.Equal(t, 5, model.ordinary)
	require.Equal(t, []time.Time{
		model.start, model.start.Add(13637 * time.Millisecond), model.start.Add(32881 * time.Millisecond),
		model.start.Add(53254 * time.Millisecond), model.start.Add(79300 * time.Millisecond),
	}, model.starts)
	require.Equal(t, 1, model.decisions)
	require.False(t, model.creditAtDecision, "round scheduling must not restore mixed-batch evidence credit")
	require.Equal(t, 1, model.final)
	require.Equal(t, model.start.Add(110370*time.Millisecond), model.decisionAt)
	require.Equal(t, model.start.Add(145185*time.Millisecond), model.decisionEnd)
	require.Equal(t, model.finalAt.Add(retrievalSynthesisBudget), model.finalDeadline)
	require.True(t, model.finalDeadline.Before(model.start.Add(retrievalOverallBudget)))
	require.Equal(t, "none", model.finalOptions.ToolChoice)
	require.Empty(t, model.finalOptions.Tools)
	require.Equal(t, 9, registered[agenttools.ToolSearchKnowledge].count())
	require.Equal(t, 1, registered[agenttools.ToolReadDocument].count())
	toolReplies := 0
	readRetained := false
	for _, message := range model.finalMessages {
		if message.Role == "tool" {
			toolReplies++
			require.NotEmpty(t, message.ToolCallID)
			readRetained = readRetained || strings.Contains(message.Content, "complete required detail")
		}
	}
	require.Equal(t, 10, toolReplies, "synthesis uses the actual complete live tool transcript")
	require.True(t, readRetained)
	require.NotContains(t, retrievalSynthesisPrompt(retrievalStopGenerationReserve), "completed search evidence")
}

func TestRoundBudgetIncompleteEvidenceCannotBuyGeneration(t *testing.T) {
	for _, mode := range []string{"pagination", "failed", "missing_read_body", "short_page", "focused_read"} {
		t.Run(mode, func(t *testing.T) {
			e, model, registered := newRoundBudgetFixture(t)
			search := registered[agenttools.ToolSearchKnowledge]
			model.lateDenial = true
			baseSearch := search.result
			search.result = func(call int) (*types.ToolResult, error) {
				result, err := baseSearch(call)
				if call == 0 && mode == "pagination" {
					result.Data["has_more"] = true
				}
				if call == 0 && mode == "failed" {
					result.Success, result.Error = false, "synthetic tool failure"
				}
				return result, err
			}
			if mode == "missing_read_body" {
				registered[agenttools.ToolReadDocument].dataFor = func(int) map[string]any {
					return map[string]any{"knowledge_id": "reserve-doc"}
				}
			}
			if mode == "short_page" || mode == "focused_read" {
				registered[agenttools.ToolReadDocument].dataFor = func(int) map[string]any {
					data := requiredReadReserveRead().Result.Data
					if mode == "short_page" {
						data["total_chunks"] = 2
					} else {
						data["focus_chunk_id"] = "search-chunk"
					}
					return data
				}
			}
			state, err := e.executeLoop(context.Background(), &types.AgentState{}, "finish required work",
				emptyMessages(), nil, "s", "m")
			require.ErrorIs(t, err, access.ErrForbidden)
			require.False(t, state.IsComplete)
			require.Empty(t, state.FinalAnswer)
			require.NotNil(t, state.LifecycleFailure)
			require.Equal(t, "access_denied", state.LifecycleFailure.Code)
			require.Equal(t, 8, model.ordinary, "a live ordinary request still has to check access")
			require.Zero(t, model.decisions)
			require.Zero(t, model.final)
		})
	}
}

func TestRoundBudgetRequiredDecisionAndLiveDenials(t *testing.T) {
	for _, mode := range []string{
		"read", "read_partial", "read_failed", "read_late", "read_metadata",
		"read_coverage", "read_rerank", "read_acl_data",
		"error", "late", "cancel", "denial", "publication_denied",
	} {
		t.Run(mode, func(t *testing.T) {
			e, model, registered := newRoundBudgetFixture(t)
			runState := &types.AgentState{}
			publicationDenials, successfulDone := 0, 0
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			model.decisionMode = mode
			read := registered[agenttools.ToolReadDocument]
			baseRead := read.result
			read.result = func(call int) (*types.ToolResult, error) {
				result, err := baseRead(call)
				if call > 0 {
					switch mode {
					case "read_partial":
						result.Data["has_more"] = true
					case "read_failed":
						result.Success, result.Error = false, "required read failed"
					case "read_late":
						model.clock.Advance(model.decisionEnd.Sub(model.clock.Now()) + time.Nanosecond)
					case "read_metadata":
						result.Data = map[string]any{"knowledge_id": "reserve-doc", "content": "detail"}
					case "read_coverage":
						result.Data["coverage_incomplete"] = true
					case "read_rerank":
						result.Data["rerank_outcome"] = "model_error"
					case "read_acl_data":
						result.Data["acl_denied"] = true
					}
				}
				return result, err
			}
			model.decisionHook = func(ctx context.Context) {
				switch mode {
				case "cancel":
					cancel()
				case "denial":
					executionFromContext(ctx).retrieval.accessDenied = errors.Join(
						context.DeadlineExceeded, access.ErrForbidden)
				}
			}
			if mode == "publication_denied" {
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					if data.Done {
						successfulDone++
						return nil
					}
					if data.Content == "" {
						return nil
					}
					publicationDenials++
					require.False(t, runState.IsComplete, "visible publication must be refused before state commit")
					require.Empty(t, runState.FinalAnswer)
					return access.ErrForbidden
				})
			}
			state, err := e.executeLoop(parent, runState, "read any necessary detail",
				emptyMessages(), nil, "s", "m")
			require.Equal(t, 5, model.ordinary)
			require.Equal(t, 1, model.decisions)
			if mode == "read" {
				require.NoError(t, err)
				require.True(t, state.IsComplete)
				require.Equal(t, 2, registered[agenttools.ToolReadDocument].count())
				require.Equal(t, 1, model.final)
				return
			}
			require.Error(t, err)
			require.False(t, state.IsComplete)
			require.Empty(t, state.FinalAnswer)
			if mode == "denial" || mode == "publication_denied" {
				require.ErrorIs(t, err, access.ErrForbidden)
			}
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "publication_denied" {
				require.Equal(t, 1, model.final)
				require.Equal(t, 1, publicationDenials, "the pre-commit visible callback must actually reject")
				require.Zero(t, successfulDone, "a rejected increment must never reach successful Done")
			} else {
				require.Zero(t, model.final, "decision failures cannot fall back to cached evidence")
			}
		})
	}
}

func TestRoundBudgetPreservesExternalWorkflowAndNewInstructions(t *testing.T) {
	t.Run("external_surface", func(t *testing.T) {
		e, model, _ := newRoundBudgetFixture(t)
		model.external = true
		external := newResultSequenceTool("call_mcp_tool", func(int) map[string]any { return map[string]any{} })
		e.toolRegistry.RegisterTool(external)
		state, err := e.executeLoop(context.Background(), &types.AgentState{}, "perform the necessary external step",
			emptyMessages(), nil, "s", "m")
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 1, external.count())
		require.Zero(t, model.decisions)
		require.Zero(t, model.final)
		for _, deadline := range external.observedDeadlines() {
			require.False(t, deadline.After(model.start.Add(retrievalTurnBudget)))
		}
	})
	t.Run("instruction_during_decision", func(t *testing.T) {
		e, model, registered := newRoundBudgetFixture(t)
		sink := &sequencedSteerSink{byPoll: map[int][]map[string]any{}}
		e.SetSteerSink(sink)
		model.decisionHook = func(context.Context) {
			model.steered = true
			sink.byPoll[sink.polls+1] = []map[string]any{steerEntry("new-work", "new required document read")}
		}
		state, err := e.executeLoop(context.Background(), &types.AgentState{}, "initial request",
			emptyMessages(), nil, "s", "m")
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, []string{"new required document read"}, sink.persisted)
		require.True(t, model.steerRead)
		require.False(t, model.staleDecision, "new work must not inherit the previous decision")
		require.True(t, model.sawSteer, "the actual provider input retains the new instruction")
		require.Equal(t, 2, registered[agenttools.ToolReadDocument].count())
		require.Equal(t, 1, model.decisions)
		require.Zero(t, model.final, "old readiness cannot finish new required work")
		require.Equal(t, "new required work completed", state.FinalAnswer)
	})
}

func TestRoundBudgetKeepsOriginalParentAndPhaseLimits(t *testing.T) {
	e, model, _ := newRoundBudgetFixture(t)
	deadline := model.start.Add(190 * time.Second)
	parent, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	state, err := e.executeLoop(parent, &types.AgentState{}, "summarize verified sources",
		emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, deadline, model.finalDeadline)
	require.False(t, model.decisionEnd.After(model.start.Add(retrievalTurnBudget)))
	require.LessOrEqual(t, model.finalDeadline.Sub(model.finalAt), retrievalSynthesisBudget)
	require.Equal(t, 1, model.decisions)
	require.Equal(t, 1, model.final)
}

func TestRoundBudgetPreservesFastOrdinaryAnswer(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("paged_%t", partial), func(t *testing.T) {
			e, model, registered := newRoundBudgetFixture(t)
			model.quickReplyAt = 4
			if partial {
				registered[agenttools.ToolReadDocument].dataFor = func(int) map[string]any {
					data := requiredReadReserveRead().Result.Data
					data["total_chunks"], data["next_offset"] = 2, 1
					return data
				}
			}
			search := registered[agenttools.ToolSearchKnowledge]
			finish := search.onCall
			search.onCall = func(call int) {
				finish(call)
				if call == 4 {
					model.clock.Advance(model.start.Add(176548 * time.Millisecond).Sub(model.clock.Now()))
				}
			}
			state, err := e.executeLoop(context.Background(), &types.AgentState{}, "finish required work",
				emptyMessages(), nil, "s", "m")
			require.NoError(t, err)
			require.True(t, state.IsComplete)
			require.Equal(t, "ordinary answer within budget", state.FinalAnswer)
			require.Equal(t, 4, model.ordinary)
			require.Zero(t, model.decisions)
			require.Zero(t, model.final)
		})
	}
}

func TestRoundBudgetListNextPageBlocksDecisionAndFinalization(t *testing.T) {
	list := types.ToolCall{Name: agenttools.ToolListDocuments, Result: &types.ToolResult{
		Success: true, Data: map[string]any{"page": 1, "next_page": 2},
	}}
	state := &types.AgentState{
		RoundSteps: []types.AgentStep{{ToolCalls: []types.ToolCall{requiredReadReserveSearch(), list}}},
	}
	require.False(t, completeGenerationFollowup(list))
	require.False(t, completedRetrievalRequests(state))
	delete(list.Result.Data, "next_page")
	require.True(t, completedRetrievalRequests(state))
}
