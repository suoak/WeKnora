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

func requiredReadReserveSearch() types.ToolCall {
	return types.ToolCall{Name: agenttools.ToolSearchKnowledge, Result: &types.ToolResult{
		Success: true, Data: map[string]any{"results": []map[string]any{{
			"chunk_id": "search-chunk", "knowledge_id": "reserve-doc",
			"knowledge_base_id": "reserve-kb", "content": "verified search body", "chunk_type": types.ChunkTypeText,
		}}},
	}}
}

func requiredReadReserveRead() types.ToolCall {
	return types.ToolCall{
		Name: agenttools.ToolReadDocument, Args: map[string]any{"id": "reserve-doc"},
		Result: &types.ToolResult{Success: true, Data: map[string]any{
			"display_type": "knowledge_chunks_list", "knowledge_id": "reserve-doc",
			"offset": 0, "page": 1, "page_size": 20, "total_chunks": int64(1), "fetched_chunks": 1,
			"document": map[string]any{"knowledge_id": "reserve-doc", "chunk_count": int64(1)},
			"chunks": []map[string]any{{
				"chunk_id": "search-chunk", "knowledge_id": "reserve-doc", "chunk_type": types.ChunkTypeText,
				"knowledge_base": "reserve-kb", "content": "complete required detail",
			}},
		}},
	}
}

func requiredReadReserveProgress(t *testing.T, start time.Time) *retrievalProgress {
	t.Helper()
	p := &retrievalProgress{}
	calls := []types.LLMToolCall{{Function: types.FunctionCall{Name: agenttools.ToolSearchKnowledge}}}
	p.beginRound(calls, start, time.Time{})
	p.observe([]types.ToolCall{requiredReadReserveSearch()}, start)
	require.True(t, p.completeSearchEvidence)
	return p
}

// This is a scheduling counterexample, not a reproduction of a production
// revocation: neither the old nor the new credit replaces live authorization.
func TestRequiredReadReserveRetainsPriorSearchCredit(t *testing.T) {
	start := time.Now()
	p := requiredReadReserveProgress(t, start)
	read := requiredReadReserveRead()
	require.False(t, completeSearchBatch([]types.ToolCall{read}), "a read never becomes a search")
	p.observe([]types.ToolCall{read}, start.Add(time.Second))
	require.True(t, p.completeSearchEvidence, "a complete linked read preserves existing credit")
	p.observe([]types.ToolCall{requiredReadReserveSearch()}, start.Add(2*time.Second))
	reserve := start.Add(retrievalTurnBudget - retrievalSynthesisBudget/2)
	require.False(t, p.reserveGeneration(reserve.Add(-time.Nanosecond)))
	require.True(t, p.reserveGeneration(reserve))
	require.False(t, p.reserveGeneration(start.Add(retrievalTurnBudget)))
	require.Equal(t, start.Add(retrievalTurnBudget), p.retrievalDeadline())
	require.Equal(t, start.Add(retrievalOverallBudget), p.overallDeadline())
	// A read cannot create credit, even when its payload happens to match a
	// source seen in a previous task or an incomplete search.
	p.completeSearchEvidence = false
	p.observe([]types.ToolCall{read}, reserve)
	require.False(t, p.reserveGeneration(reserve))
	p.observe([]types.ToolCall{requiredReadReserveSearch()}, reserve)
	require.False(t, p.reserveGeneration(reserve), "lost credit never recovers")
}

func TestRequiredReadReserveRejectsUncertainReadCredit(t *testing.T) {
	cases := []struct {
		name  string
		alter func(*types.ToolCall)
	}{
		{"failed", func(c *types.ToolCall) { c.Result.Success = false }},
		{"error_with_success", func(c *types.ToolCall) { c.Result.Error = "unavailable" }},
		{"acl", func(c *types.ToolCall) { c.Result.Error = access.ErrForbidden.Error() }},
		{"coverage", func(c *types.ToolCall) { c.Result.Error = access.ErrWebKnowledgeCoverageIncomplete.Error() }},
		{"metadata", func(c *types.ToolCall) { delete(c.Result.Data, "chunks") }},
		{"unknown_tool", func(c *types.ToolCall) { c.Name = "unknown_read" }},
		{"proxy", func(c *types.ToolCall) { c.Target = &types.ToolCallTarget{Name: agenttools.ToolReadDocument} }},
		{"missing_request", func(c *types.ToolCall) { c.Args = nil }},
		{"unrelated_request", func(c *types.ToolCall) { c.Args["id"] = "another-doc" }},
		{"query", func(c *types.ToolCall) { c.Args["query"] = "only matching passages" }},
		{"request_page", func(c *types.ToolCall) { c.Args["offset"] = 1 }},
		{"page", func(c *types.ToolCall) { c.Result.Data["offset"] = 1 }},
		{"partial_count", func(c *types.ToolCall) { c.Result.Data["total_chunks"] = 2 }},
		{"unknown_count", func(c *types.ToolCall) { delete(c.Result.Data, "total_chunks") }},
		{"wrong_header", func(c *types.ToolCall) {
			c.Result.Data["document"].(map[string]any)["knowledge_id"] = "other"
		}},
		{"wrong_document", func(c *types.ToolCall) {
			c.Result.Data["chunks"].([]map[string]any)[0]["knowledge_id"] = "other"
		}},
		{"wrong_namespace", func(c *types.ToolCall) {
			c.Result.Data["chunks"].([]map[string]any)[0]["knowledge_base"] = "other-kb"
		}},
		{"ambiguous_namespace", func(c *types.ToolCall) {
			c.Result.Data["chunks"].([]map[string]any)[0]["knowledge_base_id"] = "other-kb"
		}},
		{"unrelated_evidence", func(c *types.ToolCall) {
			c.Args["id"] = "unsearched-doc"
			c.Result.Data["knowledge_id"] = "unsearched-doc"
			c.Result.Data["document"].(map[string]any)["knowledge_id"] = "unsearched-doc"
			c.Result.Data["chunks"].([]map[string]any)[0]["knowledge_id"] = "unsearched-doc"
		}},
		{"duplicate_chunks", func(c *types.ToolCall) {
			rows := c.Result.Data["chunks"].([]map[string]any)
			c.Result.Data["chunks"] = append(rows, rows[0])
			c.Result.Data["total_chunks"], c.Result.Data["fetched_chunks"] = 2, 2
			c.Result.Data["document"].(map[string]any)["chunk_count"] = 2
		}},
		{"missing_namespace", func(c *types.ToolCall) {
			delete(c.Result.Data["chunks"].([]map[string]any)[0], "knowledge_base")
		}},
		{"empty_body", func(c *types.ToolCall) {
			c.Result.Data["chunks"].([]map[string]any)[0]["content"] = " "
		}},
	}
	for _, key := range []string{
		"incomplete", "truncated", "has_more", "partial_failures", "omitted_for_budget",
		"next_offset", "mode_fallbacks", "rerank_degraded", "coverage_incomplete", "coverage_timeout", "access_denied",
	} {
		cases = append(cases, struct {
			name  string
			alter func(*types.ToolCall)
		}{key, func(c *types.ToolCall) { c.Result.Data[key] = true }})
	}
	cases = append(cases, struct {
		name  string
		alter func(*types.ToolCall)
	}{"rerank_outcome", func(c *types.ToolCall) { c.Result.Data["rerank_outcome"] = "model_error" }})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			p := requiredReadReserveProgress(t, start)
			read := requiredReadReserveRead()
			tc.alter(&read)
			p.observe([]types.ToolCall{read}, start.Add(time.Second))
			require.False(t, p.completeSearchEvidence)
			p.observe([]types.ToolCall{requiredReadReserveSearch()}, start.Add(2*time.Second))
			require.False(t, p.reserveGeneration(start.Add(retrievalTurnBudget-retrievalSynthesisBudget/2)))
		})
	}
	for _, batch := range [][]types.ToolCall{
		{requiredReadReserveRead(), requiredReadReserveSearch()},
		{requiredReadReserveRead(), requiredReadReserveRead()},
	} {
		p := requiredReadReserveProgress(t, time.Now())
		p.observe(batch, p.started)
		require.False(t, p.completeSearchEvidence, "only an unambiguous single required read preserves credit")
	}
}

type requiredReadReserveChat struct {
	*mockChat
	clock                           *virtualClock
	mode                            string
	ordinary, decisions, final      int
	decisionDeadline, finalDeadline time.Time
	finalOptions                    chat.ChatOptions
	cancelParent                    context.CancelFunc
}

var errRequiredReadReservePublication = errors.New("synthetic synchronous publication rejection")

func (m *requiredReadReserveChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if opts.ToolChoice == "none" {
		m.final++
		m.finalDeadline, _ = ctx.Deadline()
		m.finalOptions = *opts
		response := plainAnswerResponse("verified linked detail")
		if m.mode == "publication_denied" {
			response = mockResponse{chunks: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: strings.Repeat("visible candidate ", 12)},
				{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
			}}
		}
		return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
	}
	for _, msg := range messages {
		if msg.Content != generationDecisionPrompt {
			continue
		}
		m.decisions++
		m.decisionDeadline, _ = ctx.Deadline()
		switch m.mode {
		case "timeout":
			m.clock.Advance(m.decisionDeadline.Sub(m.clock.Now()))
			return nil, context.DeadlineExceeded
		case "cancel":
			m.cancelParent()
			return nil, context.Canceled
		case "mixed_denial":
			return nil, errors.Join(context.DeadlineExceeded, access.ErrForbidden)
		case "required_read":
			response := retrievalToolResponse("decision-read", agenttools.ToolReadDocument, `{"id":"reserve-doc"}`)
			return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
		default:
			response := plainAnswerResponse("GENERATION_READY")
			return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
		}
	}
	m.ordinary++
	if m.ordinary > 3 {
		return nil, errors.New("unexpected ordinary round after linked evidence reached reserve")
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func TestRequiredReadReserveUsesExistingBoundedDecision(t *testing.T) {
	for _, mode := range []string{
		"ready", "required_read", "timeout", "cancel", "mixed_denial", "publication_denied", "steering",
	} {
		t.Run(mode, func(t *testing.T) {
			clock := newVirtualClock()
			start := clock.Now()
			model := &requiredReadReserveChat{clock: clock, mode: mode, mockChat: &mockChat{responses: []mockResponse{
				retrievalToolResponse("search-1", agenttools.ToolSearchKnowledge, `{"query":"lead"}`),
				retrievalToolResponse("read", agenttools.ToolReadDocument, `{"id":"reserve-doc"}`),
				retrievalToolResponse("search-2", agenttools.ToolSearchKnowledge, `{"query":"followup"}`),
			}}}
			e := newTestEngine(t, model, withMaxIterations(12))
			e.now = clock.Now
			search := newResultSequenceTool(agenttools.ToolSearchKnowledge, func(int) map[string]any {
				return requiredReadReserveSearch().Result.Data
			})
			search.onCall = func(int) { clock.Advance(50 * time.Second) }
			registered := registerGenerationDefaultTools(e, search)
			read := registered[agenttools.ToolReadDocument]
			read.dataFor = func(int) map[string]any { return requiredReadReserveRead().Result.Data }
			read.onCall = func(call int) {
				if call == 0 {
					clock.Advance(50 * time.Second)
				}
			}
			readDeadline := observeGenerationReadDeadline(e, read)
			parentLimit := start.Add(200 * time.Second)
			parent, cancel := context.WithDeadline(context.Background(), parentLimit)
			defer cancel()
			model.cancelParent = cancel
			if mode == "steering" {
				e.SetSteerSink(&sequencedSteerSink{byPoll: map[int][]map[string]any{
					4: {{"role": "user", "content": "new required work"}},
				}})
			}
			body, done := "", 0
			references, rejectedCandidates := 0, 0
			e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
				references++
				return nil
			})
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				data := evt.Data.(event.AgentFinalAnswerData)
				if mode == "publication_denied" {
					rejectedCandidates++
					require.False(t, data.Done, "reject a visible candidate before any completion or commit")
					require.NotEmpty(t, data.Content)
					return errors.Join(errRequiredReadReservePublication, access.ErrForbidden)
				}
				body += data.Content
				if data.Done {
					done++
				}
				return nil
			})
			state, err := e.executeLoop(parent, &types.AgentState{}, "read and summarize the linked source",
				emptyMessages(), nil, "s", "m")
			require.Equal(t, 2, search.count())
			require.Equal(t, parentLimit, func() time.Time { d, _ := parent.Deadline(); return d }())
			if mode == "steering" {
				require.Zero(t, model.decisions, "new instructions must first reach an ordinary tool-capable round")
				require.Greater(t, model.ordinary, 3)
				return
			}
			require.Equal(t, 3, model.ordinary)
			require.Equal(t, 1, model.decisions)
			reserveNow := start.Add(150 * time.Second)
			wantDecision := reserveNow.Add(start.Add(retrievalTurnBudget).Sub(reserveNow) / 2)
			require.Equal(t, wantDecision, model.decisionDeadline)
			wantReads := 1
			if mode == "required_read" {
				wantReads++
			}
			require.Equal(t, wantReads, read.count())
			if mode == "ready" || mode == "required_read" {
				require.NoError(t, err)
				require.True(t, state.IsComplete)
				require.Equal(t, "verified linked detail", state.FinalAnswer)
				require.Equal(t, state.FinalAnswer, body)
				require.Equal(t, 1, done)
				require.Equal(t, 1, model.final)
				wantFinalDeadline := minDeadline(reserveNow.Add(retrievalSynthesisBudget), parentLimit)
				require.Equal(t, wantFinalDeadline, model.finalDeadline)
				require.False(t, model.finalDeadline.After(start.Add(retrievalOverallBudget)))
				require.Empty(t, model.finalOptions.Tools)
				require.Equal(t, "none", model.finalOptions.ToolChoice)
				if mode == "required_read" {
					requireGenerationReadEarliestDeadline(t, readDeadline, wantDecision)
				}
			} else {
				require.Error(t, err)
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
				require.Empty(t, state.KnowledgeRefs)
				require.Empty(t, body)
				require.Zero(t, done)
				wantFinal := 0
				if mode == "publication_denied" {
					wantFinal = 1
				}
				require.Equal(t, wantFinal, model.final)
				if mode == "mixed_denial" || mode == "publication_denied" {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				if mode == "publication_denied" {
					require.ErrorIs(t, err, errRequiredReadReservePublication)
					require.Equal(t, 1, rejectedCandidates)
					require.Zero(t, references)
				}
			}
		})
	}
}

func TestRequiredReadReserveCannotEraseStickyDenial(t *testing.T) {
	for _, denial := range []error{
		access.ErrForbidden, access.ErrWebKnowledgeCoverageIncomplete, access.ErrWebKnowledgeCoverageTimeout,
	} {
		t.Run(fmt.Sprint(denial), func(t *testing.T) {
			start := time.Now()
			p := requiredReadReserveProgress(t, start)
			p.accessDenied = denial
			p.observe([]types.ToolCall{requiredReadReserveRead()}, start)
			require.ErrorIs(t, p.accessDenied, denial)
			require.False(t, p.completeSearchEvidence)
			require.False(t, p.reserveGeneration(start.Add(retrievalTurnBudget-retrievalSynthesisBudget/2)))
		})
	}
}
