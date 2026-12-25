package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// lmtRetrievalCall is a retrieval tool result with a real list_documents
// Data payload: the tool returns documents[].knowledge_id, and that identity
// must count as progress.
func lmtRetrievalCall(name, kbID string, knowledgeIDs ...string) types.ToolCall {
	rows := make([]map[string]any, 0, len(knowledgeIDs))
	for _, id := range knowledgeIDs {
		rows = append(rows, map[string]any{
			"knowledge_id": id,
			"title":        "Title " + id,
			"type":         "file",
			"parse_status": "completed",
		})
	}
	data := map[string]any{
		"display_type":      "document_info",
		"knowledge_base_id": kbID,
		"documents":         rows,
		"total_docs":        len(rows),
		"page":              1,
		"page_size":         len(rows),
	}
	if len(rows) == 0 {
		data["documents"] = []map[string]any{}
	}
	return types.ToolCall{Name: name, Result: &types.ToolResult{Success: true, Output: "listed", Data: data}}
}

func lmtChunkCall(name string, kbID, knowledgeID, chunkID string) types.ToolCall {
	return types.ToolCall{
		Name: name,
		Result: &types.ToolResult{
			Success: true,
			Data: map[string]any{
				"knowledge_base_id": kbID,
				"results": []map[string]any{{
					"chunk_id": chunkID, "knowledge_id": knowledgeID, "content": "text " + chunkID,
				}},
			},
		},
	}
}

func TestListDocumentsPaginationCountsProgress(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(1000, 0)
	progress.beginRound([]types.LLMToolCall{
		{ID: "a", Function: types.FunctionCall{Name: "list_documents"}},
	}, now, time.Time{})

	for i := 0; i < 3; i++ {
		call := lmtRetrievalCall("list_documents", "kb-1", "doc-page-"+string(rune('a'+i)))
		progress.observe([]types.ToolCall{call}, now)
		if i == 0 {
			progress.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb-1", "doc-page-a")}, now)
		}
	}
	require.False(t, progress.exhausted(now), "three pages of distinct documents are progress")
	require.Zero(t, progress.noEvidence)

	// Replaying the same three pages counts as already seen; identities are namespaced.
	progress.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb-1", "doc-page-a")}, now)
	progress.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb-1", "doc-page-b")}, now)
	progress.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb-1", "doc-page-c")}, now)
	require.False(t, progress.exhausted(now), "replays still need the full no-progress window")

	// Same local ID under another KB or as a chunk ID does not collide.
	progress.observe([]types.ToolCall{lmtRetrievalCall("list_documents", "kb-2", "doc-page-a")}, now)
	progress.observe([]types.ToolCall{lmtChunkCall("read_document", "kb-1", "doc-page-a", "doc-page-a")}, now)
	require.False(t, progress.exhausted(now), "namespaces separate document and chunk identities")
}

func TestListDocumentsEmptyOrFailingPagesDoNotCountProgress(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(2000, 0)
	progress.beginRound([]types.LLMToolCall{
		{ID: "a", Function: types.FunctionCall{Name: "list_documents"}},
	}, now, time.Time{})

	empty := lmtRetrievalCall("list_documents", "kb-1")
	failed := types.ToolCall{Name: "list_documents", Result: &types.ToolResult{Success: false, Error: "source denied"}}
	noID := types.ToolCall{Name: "list_documents", Result: &types.ToolResult{Success: true, Data: map[string]any{
		"display_type": "document_info", "knowledge_base_id": "kb-1", "documents": []map[string]any{{"title": "no id"}},
	}}}

	for i := 0; i < 4; i++ {
		progress.observe([]types.ToolCall{empty}, now)
		progress.observe([]types.ToolCall{failed}, now)
		progress.observe([]types.ToolCall{noID}, now)
	}
	require.True(t, progress.exhausted(now), "no identity and no visible change reach the no-progress stop")
	require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))
}

func TestRetrievalTwelveCallsNoticeDoesNotStopNewEvidence(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(3000, 0)
	progress.beginRound([]types.LLMToolCall{
		{ID: "a", Function: types.FunctionCall{Name: "search_knowledge"}},
	}, now, time.Time{})

	for i := 0; i < 12; i++ {
		progress.observe([]types.ToolCall{lmtChunkCall("search_knowledge",
			"kb-1",
			"doc-1",
			"c-"+string(rune('a'+i)))},
			now)
	}
	require.False(t, progress.exhausted(now), "12 calls alone must not stop retrieval")
	notice := progress.takeNotice()
	require.Contains(t, notice, "12 retrieval tool calls")
	require.Empty(t, progress.takeNotice(), "the convergence notice is one-time")

	// A 13th call with new evidence still runs; the 24th call is the hard limit.
	for i := 12; i < maxRetrievalToolCalls-1; i++ {
		progress.observe([]types.ToolCall{lmtChunkCall("search_knowledge",
			"kb-1",
			"doc-1",
			"c-"+string(rune('a'+i)))},
			now)
		require.False(t, progress.exhausted(now), "call %d is below the call limit", i+1)
	}
	progress.observe([]types.ToolCall{lmtChunkCall("search_knowledge", "kb-1", "doc-1", "c-final")}, now)
	require.Equal(t, maxRetrievalToolCalls, progress.calls)
	require.True(t, progress.exhausted(now))
	require.Equal(t, retrievalStopCallLimit, progress.stopReasonAt(now))
}

func TestRetrievalParallelBatchCanCrossCallLimit(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(4000, 0)
	progress.beginRound([]types.LLMToolCall{
		{ID: "a", Function: types.FunctionCall{Name: "read_document"}},
		{ID: "b", Function: types.FunctionCall{Name: "read_document"}},
	}, now, time.Time{})

	batch := []types.ToolCall{
		lmtChunkCall("read_document", "kb-1", "doc-1", "c-1"),
		lmtChunkCall("read_document", "kb-1", "doc-1", "c-2"),
	}
	for i := 0; i < 11; i++ {
		progress.observe([]types.ToolCall{
			lmtChunkCall("read_document", "kb-1", "doc-1", "c-"+string(rune('a'+i*2))),
			lmtChunkCall("read_document", "kb-1", "doc-1", "c-"+string(rune('b'+i*2))),
		}, now)
		require.False(t, progress.exhausted(now))
	}
	require.Equal(t, 22, progress.calls)
	_ = batch
	progress.observe([]types.ToolCall{
		lmtChunkCall("read_document", "kb-1", "doc-1", "c-x"),
		lmtChunkCall("read_document", "kb-1", "doc-1", "c-y"),
		lmtChunkCall("read_document", "kb-1", "doc-1", "c-z"),
	}, now)
	require.Equal(t, 25, progress.calls, "a completed batch of three crosses the 24-call boundary")
	require.True(t, progress.exhausted(now))
	require.Equal(t, retrievalStopCallLimit, progress.stopReasonAt(now))
}

func TestRetrievalRepeatedBatchesFollowUpstreamThreeSixAndFourEight(t *testing.T) {
	now := time.Unix(5000, 0)
	t.Run("identical batches notify at 3 and stop at 6", func(t *testing.T) {
		var progress retrievalProgress
		call := types.ToolCall{
			Name: "search_knowledge", Args: map[string]any{"query": "q"},
			Result: &types.ToolResult{Success: true, Output: "same output"},
		}
		for i := 1; i <= maxRepeatedRetrievalRounds; i++ {
			progress.observe([]types.ToolCall{call}, now)
			if i < repeatedRetrievalRoundNoticeAt {
				require.Empty(t, progress.takeNotice(), "round %d should not notify yet", i)
			} else if i == repeatedRetrievalRoundNoticeAt {
				require.Contains(t, progress.takeNotice(), "repeated")
			}
			if i < maxRepeatedRetrievalRounds {
				require.False(t, progress.exhausted(now), "round %d is below the stop boundary", i)
			}
		}
		require.True(t, progress.exhausted(now))
		require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))
	})

	t.Run("alternating calls notify at 4 repeated batches and stop at 8", func(t *testing.T) {
		var progress retrievalProgress
		a := types.ToolCall{
			Name: "search_knowledge", Args: map[string]any{"query": "a"},
			Result: &types.ToolResult{Success: true, Output: "a"},
		}
		b := types.ToolCall{
			Name: "search_knowledge", Args: map[string]any{"query": "b"},
			Result: &types.ToolResult{Success: true, Output: "b"},
		}
		var noticedAt int
		// The first batch introduces the observations, so the repeated streak
		// (upstream `repeated`) starts with the second batch, exactly as in
		// Tencent/WeKnora tool_cycle_test.go (notice at call index 8).
		for i := 1; i <= maxCyclicRetrievalRounds+1; i++ {
			batch := []types.ToolCall{a, b}
			if i%2 == 0 {
				batch = []types.ToolCall{b, a}
			}
			progress.observe(batch, now)
			if strings.Contains(progress.takeNotice(), retrievalRepeatNotice) && noticedAt == 0 {
				noticedAt = i
			}
			if i < maxCyclicRetrievalRounds+1 {
				require.False(t, progress.exhausted(now), "batch %d is below the cyclic stop", i)
			}
		}
		require.Equal(t, cyclicRetrievalRoundNoticeAt+1, noticedAt)
		require.True(t, progress.exhausted(now))
		require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))
	})
}

func TestRetrievalRepeatingQueryOrOffsetWithoutNewEvidenceDoesNotEscape(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(6000, 0)
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		now,
		time.Time{})

	// Changing query and offset changes the request, not the returned evidence.
	// The first call establishes the evidence; eight no-new-evidence rounds
	// (upstream's cyclic stop) are then required.
	for i := 1; i <= maxCyclicRetrievalRounds+1; i++ {
		call := types.ToolCall{
			Name: "search_knowledge",
			Args: map[string]any{"query": "query-" + string(rune('a'+i)), "offset": i * 20},
			Result: &types.ToolResult{
				Success: true,
				Data: map[string]any{
					"query":  "query-" + string(rune('a'+i)),
					"offset": i * 20,
					"results": []map[string]any{{
						"chunk_id": "chunk-same", "knowledge_id": "doc-1",
						"content": "same", "score": 0.9,
					}},
				},
			},
		}
		progress.observe([]types.ToolCall{call}, now)
		if i <= maxCyclicRetrievalRounds {
			require.False(t, progress.exhausted(now), "round %d must stay within the no-progress window", i)
		}
	}
	require.True(t, progress.exhausted(now), "request parameter churn must not mask a repeated result")
	require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))
}

func TestRetrievalVisibleContentChangeIsProgress(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(7000, 0)
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "read_document"},
	}},
		now,
		time.Time{})

	for i := 0; i < maxCyclicRetrievalRounds+2; i++ {
		call := lmtChunkCall("read_document", "kb-1", "doc-1", "chunk-same")
		call.Result.Data["results"] = []map[string]any{{
			"chunk_id": "chunk-same", "knowledge_id": "doc-1",
			"content": "updated body " + string(rune('a'+i)),
		}}
		progress.observe([]types.ToolCall{call}, now)
		require.False(t, progress.exhausted(now), "visible text change at round %d is progress", i+1)
	}
}

func TestRetrievalDiagnosticNoiseIsNotProgress(t *testing.T) {
	var progress retrievalProgress
	now := time.Unix(8000, 0)
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		now,
		time.Time{})

	for i := 0; i < maxCyclicRetrievalRounds; i++ {
		call := types.ToolCall{
			Name: "search_knowledge", Args: map[string]any{"query": "same"},
			Result: &types.ToolResult{Success: true, Data: map[string]any{
				"trace_id": "t-" + string(rune('a'+i)), "request_id": "r-" + string(rune('a'+i)),
				"latency_ms": i * 7,
				"results":    []map[string]any{{"chunk_id": "c1", "knowledge_id": "d1", "content": "body"}},
			}},
		}
		progress.observe([]types.ToolCall{call}, now)
	}
	require.True(t, progress.exhausted(now))
	require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))
}

func TestRetrievalFailureNormalizationAndMixedTools(t *testing.T) {
	now := time.Unix(9000, 0)
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "read_document"},
	}},
		now,
		time.Time{})
	for i := 0; i < maxRepeatedRetrievalRounds; i++ {
		// Different diagnostic text on the same failing call is still one repeated failure.
		call := types.ToolCall{
			Name: "read_document", Args: map[string]any{"id": "d1"},
			Result: &types.ToolResult{Success: false, Error: "disk hiccup " + string(rune('a'+i))},
		}
		progress.observe([]types.ToolCall{call}, now)
	}
	require.True(t, progress.exhausted(now))
	require.Equal(t, retrievalStopNoProgress, progress.stopReasonAt(now))

	var mixed retrievalProgress
	mixed.beginRound([]types.LLMToolCall{
		{ID: "a", Function: types.FunctionCall{Name: "search_knowledge"}},
		{ID: "b", Function: types.FunctionCall{Name: "call_mcp_tool"}},
	}, now, time.Time{})
	require.True(t, mixed.disabled)
	require.False(t, mixed.exhausted(now.Add(24*time.Hour)),
		"a mixed/external MCP batch opts out of the retrieval detector")
}

func TestRetrievalDeadlineIncludesSynthesisAndParent(t *testing.T) {
	start := time.Unix(10000, 0)
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		start,
		time.Time{})

	require.Equal(t, start.Add(180*time.Second), progress.retrievalDeadline())
	require.Equal(t, start.Add(240*time.Second), progress.overallDeadline())

	require.False(t, progress.exhausted(start.Add(179*time.Second)))
	require.True(t, progress.exhausted(start.Add(180*time.Second)))
	require.Equal(t, retrievalStopRetrievalDeadline, progress.stopReasonAt(start.Add(180*time.Second)))

	// Synthesis after the retrieval deadline gets the remaining overall window
	// until the 60s synthesis budget cap.
	deadline := progress.synthesisDeadline(start.Add(180 * time.Second))
	require.Equal(t, start.Add(240*time.Second), deadline)
	require.Equal(t, start.Add(180*time.Second), progress.synthesisDeadline(start.Add(120*time.Second)))

	// A shorter parent deadline always wins.
	parent := start.Add(90 * time.Second)
	var bounded retrievalProgress
	bounded.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		start,
		parent)
	require.Equal(t, parent, bounded.overallDeadline())
	require.Equal(t, start.Add(70*time.Second), bounded.synthesisDeadline(start.Add(10*time.Second)),
		"the 60s synthesis budget is shorter than the remaining parent window")
	require.Equal(t, parent, bounded.synthesisDeadline(start.Add(40*time.Second)),
		"a parent deadline inside the synthesis window still wins")
	require.True(t, bounded.exhausted(parent))
	require.Equal(t, retrievalStopOverallDeadline, bounded.stopReasonAt(parent))

	// After the overall window no synthesis context can be derived.
	_, _, ok := progress.synthesisContext(context.Background(), start.Add(240*time.Second))
	require.False(t, ok)
	ctx, cancel, ok := progress.synthesisContext(context.Background(), start.Add(185*time.Second))
	require.True(t, ok)
	defer cancel()
	deadlineAt, has := ctx.Deadline()
	require.True(t, has)
	require.Equal(t, start.Add(240*time.Second), deadlineAt)
}

func TestRetrievalSynthesisContextRejectsCancelledParent(t *testing.T) {
	start := time.Unix(11000, 0)
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "search_knowledge"},
	}},
		start,
		time.Time{})

	parent, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, ok := progress.synthesisContext(parent, start.Add(10*time.Second))
	require.False(t, ok, "a cancelled parent must not start a synthesis call")
}

func TestClassifyRetrievalAccessError(t *testing.T) {
	err := classifyRetrievalAccessError("Knowledge access changed; tool output was withheld")
	require.ErrorIs(t, err, access.ErrForbidden)
	err = classifyRetrievalAccessError("authorized knowledge coverage is incomplete; retry this question")
	require.ErrorIs(t, err, access.ErrWebKnowledgeCoverageIncomplete)
	require.Nil(t, classifyRetrievalAccessError("no matching chunks"))
}

func TestRetrievalPromptMatchesStopReason(t *testing.T) {
	require.Contains(t, retrievalSynthesisPrompt(retrievalStopCallLimit), "tool-call limit")
	require.Contains(t, retrievalSynthesisPrompt(retrievalStopNoProgress), "without new evidence")
	require.Contains(t, retrievalSynthesisPrompt(retrievalStopRetrievalDeadline), "retrieval time window")
	require.Contains(t, strings.ToLower(retrievalSynthesisPrompt(retrievalStopOverallDeadline)), "time window")
}

// Independent review regression: a guarded chat adapter closes its output
// channel on ctx.Done() without synthesizing an error chunk. A provisional
// non-terminal answer must not become a completed final answer.
type retrievalCancelClosingChat struct{ *mockChat }

func (m *retrievalCancelClosingChat) ChatStream(
	ctx context.Context,
	_ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	ch := make(chan types.StreamResponse)
	go func() {
		defer close(ch)
		select {
		case ch <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "unvalidated partial"}:
		case <-ctx.Done():
			return
		}
		<-ctx.Done()
	}()
	return ch, nil
}

func TestRetrievalSynthesisCanceledStreamMustNotCompletePartial(t *testing.T) {
	engine := newTestEngine(t, &mockChat{})
	engine.chatModel = &retrievalCancelClosingChat{&mockChat{}}
	var done int
	engine.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	state := &types.AgentState{}
	err := engine.streamFinalAnswerWithPrompt(ctx, "synthetic", state, "review", emptyMessages(), "final")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, state.FinalAnswer)
	require.Zero(t, done)
}

func TestRetrievalInvisibleDirectoryFieldsDoNotResetProgress(t *testing.T) {
	engine := newTestEngine(t, &mockChat{})
	var p retrievalProgress
	now := time.Now()
	var visible string
	for i := 0; i < 10; i++ {
		call := lmtRetrievalCall("list_documents", "kb", "doc")
		row := call.Result.Data["documents"].([]map[string]any)[0]
		// Directory renderer exposes YYYY-MM-DD only and omits file_size.
		row["updated_at"] = fmt.Sprintf("2026-12-21T12:00:%02dZ", i)
		row["file_size"] = 100 + i
		rendered := engine.modelContext.ModelToolResultForTool(call.Name, call.Result)
		if i == 0 {
			visible = rendered
		} else {
			require.Equal(t, visible, rendered)
		}
		p.observe([]types.ToolCall{call}, now)
	}
	require.True(t, p.exhausted(now), "identical model-visible evidence must reach a no-progress boundary")
}

func TestRetrievalNewKBNamespaceResetsLoopStreak(t *testing.T) {
	var p retrievalProgress
	now := time.Now()
	for i := 0; i < 6; i++ {
		call := lmtChunkCall("search_knowledge", fmt.Sprintf("kb-%d", i), "same-local-doc", "same-local-chunk")
		call.Args = map[string]any{"query": "same query"}
		row := call.Result.Data["results"].([]map[string]any)[0]
		row["knowledge_base_id"] = fmt.Sprintf("kb-%d", i)
		p.observe([]types.ToolCall{call}, now)
	}
	require.Equal(t, 6, p.seenCount, "every authorized KB namespace supplied new evidence")
	require.False(t, p.exhausted(now), "new namespaced evidence must clear the no-progress streak")
}

// A visible deep_read change (match snippet/role shown by the renderer) must
// count as progress, while an invisible field change must not.
func TestRetrievalDeepReadVisibleChangeCountsAsProgress(t *testing.T) {
	now := time.Now()
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "read_document"},
	}},
		now,
		time.Time{})

	call := func(snippet, role string) types.ToolCall {
		return types.ToolCall{Name: "read_document", Result: &types.ToolResult{Success: true, Data: map[string]any{
			"display_type": "knowledge_chunks_list",
			"knowledge_id": "doc-1",
			"chunks": []map[string]any{{
				"chunk_id": "chunk-1", "knowledge_id": "doc-1",
				"content": "body", "match_snippet": snippet, "role": role,
				"chunk_index": 0, "chunk_type": "text",
			}},
			"document": map[string]any{"knowledge_id": "doc-1", "title": "Doc", "chunk_count": 1},
		}}}
	}
	// Same chunk, visible transient metadata (role/match_snippet) changes.
	for i := 0; i < maxCyclicRetrievalRounds+4; i++ {
		progress.observe([]types.ToolCall{call("snippet-"+string(rune('a'+i)), "context_before")}, now)
		require.False(t, progress.exhausted(now), "visible deep-read change at round %d is progress", i+1)
	}
	// Invisible-only change (same rendered view) must not reset progress.
	var quiet retrievalProgress
	quiet.beginRound([]types.LLMToolCall{{
		ID:       "a",
		Function: types.FunctionCall{Name: "read_document"},
	}},
		now,
		time.Time{})
	for i := 0; i < maxCyclicRetrievalRounds+1; i++ {
		row := call("same", "focus")
		rows := row.Result.Data["chunks"].([]map[string]any)
		rows[0]["knowledge_id"] = "doc-1"
		rows[0]["content"] = "body"
		rows[0]["match_snippet"] = "same"
		if i > 0 {
			rows[0]["chunk_index"] = 0 // unchanged visible view
		}
		quiet.observe([]types.ToolCall{row}, now)
	}
	require.True(t, quiet.exhausted(now), "unchanged rendered deep-read must reach a bound")
}

func TestObserveAccessDeniedNonTimeoutPrecedence(t *testing.T) {
	callErr := func(err error) types.ToolCall {
		return types.ToolCall{Name: "search_knowledge", Result: &types.ToolResult{
			Success: false, Error: err.Error(),
		}}
	}
	t.Run("authorization denial then timeout keeps denial", func(t *testing.T) {
		var progress retrievalProgress
		progress.observeAccessDenied(callErr(access.ErrForbidden))
		progress.observeAccessDenied(callErr(access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)))
		require.ErrorIs(t, progress.accessDenied, access.ErrForbidden)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(progress.accessDenied))
	})
	t.Run("timeout then authorization denial keeps denial", func(t *testing.T) {
		var progress retrievalProgress
		progress.observeAccessDenied(callErr(access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)))
		progress.observeAccessDenied(callErr(access.ErrForbidden))
		require.ErrorIs(t, progress.accessDenied, access.ErrForbidden)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(progress.accessDenied))
	})
	t.Run("errors.Join denial and timeout keeps denial", func(t *testing.T) {
		joined := errors.Join(access.ErrForbidden,
			access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded))
		var progress retrievalProgress
		progress.observeAccessDenied(callErr(joined))
		require.ErrorIs(t, progress.accessDenied, access.ErrForbidden)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(progress.accessDenied))
	})
	t.Run("non-timeout incomplete coverage wins over timeout", func(t *testing.T) {
		var progress retrievalProgress
		progress.observeAccessDenied(callErr(access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)))
		progress.observeAccessDenied(callErr(access.ErrWebKnowledgeCoverageIncomplete))
		require.ErrorIs(t, progress.accessDenied, access.ErrWebKnowledgeCoverageIncomplete)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(progress.accessDenied))
	})
}

func TestClassifyRetrievalAccessErrorPrecedence(t *testing.T) {
	for _, message := range []string{
		"kb_access: forbidden; authorized knowledge coverage timed out; retry this question",
		"kb_access: unauthorized: authorized knowledge coverage is incomplete; retry this question",
	} {
		err := classifyRetrievalAccessError(message)
		require.ErrorIs(t, err, access.ErrForbidden, message)
		require.False(t, access.IsWebKnowledgeCoverageTimeout(err), message)
	}
	require.False(t, access.IsWebKnowledgeCoverageTimeout(
		classifyRetrievalAccessError("authorized knowledge coverage is incomplete; retry this question")))
	require.True(t, access.IsWebKnowledgeCoverageTimeout(
		classifyRetrievalAccessError(
			"authorized knowledge coverage timed out; retry this question with a narrower scope")))
}
