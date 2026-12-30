package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type reserveBoundaryKnowledge struct {
	interfaces.KnowledgeService
	rows    []*types.Knowledge
	listErr error
}

func (s *reserveBoundaryKnowledge) GetKnowledgeByIDOnly(
	_ context.Context, stringID string,
) (*types.Knowledge, error) {
	for _, row := range s.rows {
		if stringID == row.ID {
			return row, nil
		}
	}
	return nil, errors.New("synthetic missing document")
}

func (s *reserveBoundaryKnowledge) ListPagedKnowledgeByKnowledgeBaseID(
	_ context.Context, kbID string, _ *types.Pagination, _ types.KnowledgeListFilter,
) (*types.PageResult, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	var rows []*types.Knowledge
	for _, row := range s.rows {
		if row.KnowledgeBaseID == kbID {
			rows = append(rows, row)
		}
	}
	return &types.PageResult{Data: rows, Total: int64(len(rows))}, nil
}

type reserveBoundaryRepository struct {
	interfaces.ChunkRepository
	t    *testing.T
	rows []*types.Chunk
}

func (r *reserveBoundaryRepository) ListPagedChunksByKnowledgeID(
	_ context.Context, tenant uint64, id string, page *types.Pagination, kinds []types.ChunkType,
	_ []string, _ string, _ string, _ string, _ string, enabled *bool,
) ([]*types.Chunk, int64, error) {
	r.t.Helper()
	require.Equal(r.t, uint64(7), tenant)
	require.NotNil(r.t, enabled)
	require.True(r.t, *enabled)
	require.ElementsMatch(r.t, []types.ChunkType{types.ChunkTypeText, types.ChunkTypeFAQ}, kinds)
	var eligible []*types.Chunk
	for _, row := range r.rows {
		if row.KnowledgeID != id || !row.IsEnabled {
			continue
		}
		for _, kind := range kinds {
			if row.ChunkType == kind {
				eligible = append(eligible, row)
				break
			}
		}
	}
	start := min((page.Page-1)*page.PageSize, len(eligible))
	end := min(start+page.PageSize, len(eligible))
	return eligible[start:end], int64(len(eligible)), nil
}

func (*reserveBoundaryRepository) ListChunksByParentIDs(
	context.Context, uint64, []string,
) ([]*types.Chunk, error) {
	return nil, nil
}

type reserveBoundaryChunks struct {
	interfaces.ChunkService
	repo *reserveBoundaryRepository
}

func (s *reserveBoundaryChunks) GetRepository() interfaces.ChunkRepository { return s.repo }
func (s *reserveBoundaryChunks) GetChunkByIDOnly(_ context.Context, id string) (*types.Chunk, error) {
	for _, row := range s.repo.rows {
		if row.ID == id {
			return row, nil
		}
	}
	return nil, errors.New("synthetic missing chunk")
}

func reserveBoundaryTool(t *testing.T, kinds []types.ChunkType, denied bool) *agenttools.ReadDocumentTool {
	t.Helper()
	doc := &types.Knowledge{
		ID: "reserve-doc", TenantID: 7, KnowledgeBaseID: "reserve-kb", Title: "Synthetic document",
		Type: "file", ParseStatus: "completed",
	}
	repo := &reserveBoundaryRepository{t: t}
	for i, kind := range kinds {
		repo.rows = append(repo.rows, &types.Chunk{
			ID: []string{"search-chunk", "second-chunk"}[i], KnowledgeID: doc.ID,
			KnowledgeBaseID: doc.KnowledgeBaseID, TenantID: 7, IsEnabled: true,
			ChunkIndex: i, ChunkType: kind, Content: []string{"alpha body", "beta body"}[i],
		})
	}
	target := &types.SearchTarget{
		Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: doc.KnowledgeBaseID, TenantID: 7,
	}
	knowledge := &reserveBoundaryKnowledge{rows: []*types.Knowledge{doc}}
	if denied {
		allowed := &types.Knowledge{
			ID: "another-document", TenantID: doc.TenantID, KnowledgeBaseID: doc.KnowledgeBaseID,
		}
		knowledge.rows = append(knowledge.rows, allowed)
		repo.rows = append(repo.rows, &types.Chunk{
			ID: "allowed-chunk", KnowledgeID: allowed.ID, KnowledgeBaseID: allowed.KnowledgeBaseID,
			TenantID: allowed.TenantID, IsEnabled: true, ChunkType: types.ChunkTypeText, Content: "in-scope detail",
		})
		target.Type = types.SearchTargetTypeKnowledge
		target.KnowledgeIDs = []string{allowed.ID}
	}
	return agenttools.NewReadDocumentTool(knowledge, &reserveBoundaryChunks{repo: repo}, types.SearchTargets{target})
}

func reserveBoundaryCall(t *testing.T, tool types.Tool, input map[string]any) types.ToolCall {
	t.Helper()
	args, err := json.Marshal(input)
	require.NoError(t, err)
	result, err := tool.Execute(context.Background(), args)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Success)
	return types.ToolCall{Name: tool.Name(), Args: input, Result: result}
}

func TestRequiredReadReserveRealToolWholePageAndFocus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input map[string]any
		want  bool
	}{
		{"whole_first_page", map[string]any{"id": "reserve-doc"}, true},
		{"text_focus", map[string]any{"id": "search-chunk"}, false},
		{"image_focus_equal_counts", map[string]any{"id": "second-chunk"}, false},
		{"query_fragment", map[string]any{"id": "reserve-doc", "query": "alpha"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := reserveBoundaryTool(t, []types.ChunkType{types.ChunkTypeText, types.ChunkTypeImageCaption}, false)
			call := reserveBoundaryCall(t, tool, tc.input)
			if tc.name == "image_focus_equal_counts" {
				require.EqualValues(t, 1, call.Result.Data["total_chunks"])
				require.Equal(t, 1, call.Result.Data["fetched_chunks"])
				header := call.Result.Data["document"].(map[string]any)
				require.EqualValues(t, 1, header["chunk_count"])
				require.NotContains(t, call.Result.Data, "page")
				require.NotContains(t, call.Result.Data, "offset")
			}
			start := time.Now()
			p := requiredReadReserveProgress(t, start)
			p.observe([]types.ToolCall{call}, start)
			require.Equal(t, tc.want, p.completeSearchEvidence)
		})
	}
}

func TestRequiredReadReserveRequiresEverySearchHit(t *testing.T) {
	tool := reserveBoundaryTool(t, []types.ChunkType{types.ChunkTypeText, types.ChunkTypeFAQ}, false)
	for _, input := range []map[string]any{
		{"id": "reserve-doc"}, {"id": "reserve-doc", "limit": 1}, {"id": "reserve-doc", "offset": 1},
	} {
		call := reserveBoundaryCall(t, tool, input)
		search := requiredReadReserveSearch()
		rows := search.Result.Data["results"].([]map[string]any)
		// The search and read renderers use faq_id for the same underlying Chunk.ID.
		search.Result.Data["results"] = append(rows, map[string]any{
			"faq_id": "second-chunk", "knowledge_id": "reserve-doc", "chunk_type": types.ChunkTypeFAQ,
			"knowledge_base_id": "reserve-kb", "content": "second verified hit",
		})
		if len(input) == 1 {
			readRows := call.Result.Data["chunks"].([]map[string]any)
			require.Len(t, readRows, 2)
			require.Equal(t, "search-chunk", readRows[0]["chunk_id"])
			require.NotContains(t, readRows[0], "faq_id")
			require.Equal(t, "second-chunk", readRows[1]["faq_id"])
			require.Equal(t, types.ChunkTypeFAQ, readRows[1]["chunk_type"])
			require.NotContains(t, readRows[1], "chunk_id")
		}
		p := &retrievalProgress{}
		p.observe([]types.ToolCall{search}, time.Now())
		p.observe([]types.ToolCall{call}, p.started)
		require.Equal(t, len(input) == 1, p.completeSearchEvidence)
	}
	// A genuine whole first page can omit a prior search hit of a different
	// chunk type: eligible text/FAQ counts alone cannot prove that coverage.
	imageTool := reserveBoundaryTool(t, []types.ChunkType{types.ChunkTypeText, types.ChunkTypeImageCaption}, false)
	call := reserveBoundaryCall(t, imageTool, map[string]any{"id": "reserve-doc"})
	p := requiredReadReserveProgress(t, time.Now())
	search := requiredReadReserveSearch()
	imageHit := search.Result.Data["results"].([]map[string]any)[0]
	imageHit["chunk_id"] = "second-chunk"
	imageHit["chunk_type"] = types.ChunkTypeImageCaption
	p.observe([]types.ToolCall{search}, p.started)
	p.observe([]types.ToolCall{call}, p.started)
	require.False(t, p.completeSearchEvidence, "all prior same-namespace hits must be returned")
	p.observe([]types.ToolCall{requiredReadReserveSearch()}, p.started)
	require.False(t, p.completeSearchEvidence, "missing-hit credit cannot be restored")
}

func TestRequiredReadReserveRejectsAmbiguousChunkIdentity(t *testing.T) {
	toFAQ := func(row map[string]any) {
		row["chunk_type"] = types.ChunkTypeFAQ
		row["faq_id"] = row["chunk_id"]
		delete(row, "chunk_id")
	}
	for _, tc := range []struct {
		name      string
		apply     func(hit, row map[string]any)
		priorText bool
	}{
		{"text_with_faq_alias", func(_, row map[string]any) { row["faq_id"] = "search-chunk" }, false},
		{"text_with_conflicting_alias", func(_, row map[string]any) { row["faq_id"] = "another" }, false},
		{"text_with_null_alias", func(_, row map[string]any) { row["faq_id"] = nil }, false},
		{"faq_with_text_field_only", func(_, row map[string]any) { row["chunk_type"] = types.ChunkTypeFAQ }, false},
		{"faq_with_empty_id", func(_, row map[string]any) {
			toFAQ(row)
			row["faq_id"] = ""
		}, false},
		{"faq_hit_text_row", func(hit, _ map[string]any) { toFAQ(hit) }, false},
		{"text_hit_faq_row", func(_, row map[string]any) { toFAQ(row) }, false},
		{"conflicting_prior_kinds", func(hit, _ map[string]any) { toFAQ(hit) }, true},
		{"untyped_search_hit", func(hit, _ map[string]any) { delete(hit, "chunk_type") }, false},
		{"ambiguous_search_hit", func(hit, _ map[string]any) { hit["faq_id"] = "another" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			search, read := requiredReadReserveSearch(), requiredReadReserveRead()
			hit := search.Result.Data["results"].([]map[string]any)[0]
			row := read.Result.Data["chunks"].([]map[string]any)[0]
			tc.apply(hit, row)
			p := &retrievalProgress{}
			start := time.Now()
			if tc.priorText {
				p.observe([]types.ToolCall{requiredReadReserveSearch()}, start)
			}
			p.observe([]types.ToolCall{search}, start)
			require.True(t, p.completeSearchEvidence, "ordinary search completion still uses its existing contract")
			p.observe([]types.ToolCall{read}, start)
			require.False(t, p.completeSearchEvidence)
		})
	}
}

func TestRequiredReadReserveScopeMistakesAllowCorrection(t *testing.T) {
	listDoc := &types.Knowledge{ID: "reserve-doc", TenantID: 7, KnowledgeBaseID: "reserve-kb"}
	listTargets := types.SearchTargets{{
		Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: listDoc.KnowledgeBaseID, TenantID: listDoc.TenantID,
	}}
	list := agenttools.NewListDocumentsTool(&reserveBoundaryKnowledge{rows: []*types.Knowledge{listDoc}}, listTargets)
	for _, tc := range []struct {
		name      string
		tool      types.Tool
		mistake   json.RawMessage
		corrected map[string]any
		message   string
		wantDoc   string
	}{
		{
			name: "mention_read", tool: reserveBoundaryTool(t, []types.ChunkType{types.ChunkTypeText}, true),
			mistake: json.RawMessage(`{"id":"reserve-doc"}`), corrected: map[string]any{"id": "another-document"},
			message: "not within the current @mention scope", wantDoc: "another-document",
		},
		{
			name: "agent_list", tool: list, mistake: json.RawMessage(`{"knowledge_base_id":"another-kb"}`),
			corrected: map[string]any{"knowledge_base_id": listDoc.KnowledgeBaseID},
			message:   "not within the current Agent scope", wantDoc: listDoc.ID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.tool.Execute(context.Background(), tc.mistake)
			require.ErrorContains(t, err, tc.message)
			require.False(t, isNonTimeoutAccessDenied(err))
			require.NotNil(t, result)
			require.False(t, result.Success)

			p := requiredReadReserveProgress(t, time.Now())
			reserve := p.started.Add(retrievalTurnBudget - retrievalSynthesisBudget/2)
			require.True(t, p.reserveGeneration(reserve))
			p.observe([]types.ToolCall{{Name: tc.tool.Name(), Result: result}}, p.started)
			require.NoError(t, p.accessDenied)
			require.Equal(t, retrievalStopNone, p.stopReasonAt(reserve))
			require.False(t, p.reserveGeneration(reserve))

			corrected := reserveBoundaryCall(t, tc.tool, tc.corrected)
			require.Contains(t, corrected.Result.Output, tc.wantDoc)
			p.observe([]types.ToolCall{corrected}, p.started)
			p.observe([]types.ToolCall{requiredReadReserveSearch()}, p.started)
			require.Equal(t, retrievalStopNone, p.stopReasonAt(reserve))
			require.False(t, p.completeSearchEvidence, "successful correction does not restore reserve credit")
			require.False(t, p.reserveGeneration(reserve))
		})
	}
}

func TestRequiredReadReserveTypedListDenialStaysSticky(t *testing.T) {
	targets := types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "reserve-kb"}}
	for name, cause := range map[string]error{
		"authorization": access.ErrUnauthorized,
		"mixed":         errors.Join(access.ErrWebKnowledgeCoverageTimeout, access.ErrForbidden),
	} {
		t.Run(name, func(t *testing.T) {
			list := agenttools.NewListDocumentsTool(&reserveBoundaryKnowledge{listErr: cause}, targets)
			result, err := list.Execute(context.Background(), json.RawMessage(`{"knowledge_base_id":"reserve-kb"}`))
			require.ErrorIs(t, err, cause)
			require.True(t, isNonTimeoutAccessDenied(err))
			require.NotNil(t, result)
			require.False(t, result.Success)
			p := requiredReadReserveProgress(t, time.Now())
			p.observe([]types.ToolCall{{Name: list.Name(), Result: result}}, p.started)
			p.observe([]types.ToolCall{requiredReadReserveSearch()}, p.started)
			require.ErrorIs(t, p.accessDenied, access.ErrForbidden)
			require.Equal(t, retrievalStopAccessDenied, p.stopReasonAt(p.started))
			require.False(t, p.completeSearchEvidence)
		})
	}
}

type reserveNaturalSteerChat struct {
	*mockChat
	clock                      *virtualClock
	ordinary, decisions, final int
	newInstructionSeen         bool
}

func (m *reserveNaturalSteerChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	if opts.ToolChoice == "none" {
		m.final++
		response := plainAnswerResponse("old evidence must not finish new instructions")
		return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
	}
	for _, msg := range messages {
		if msg.Content == generationDecisionPrompt {
			m.decisions++
			response := plainAnswerResponse("GENERATION_READY")
			return (&mockChat{responses: []mockResponse{response}}).ChatStream(ctx, messages, opts)
		}
	}
	m.ordinary++
	if m.ordinary == 3 {
		m.clock.Advance(50 * time.Second)
	}
	if m.ordinary == 4 {
		for _, msg := range messages {
			m.newInstructionSeen = m.newInstructionSeen || strings.Contains(msg.Content, "new required work")
		}
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func TestRequiredReadReserveNaturalStopSteeringInvalidatesCredit(t *testing.T) {
	clock := newVirtualClock()
	model := &reserveNaturalSteerChat{clock: clock, mockChat: &mockChat{responses: []mockResponse{
		retrievalToolResponse("search", agenttools.ToolSearchKnowledge, `{"query":"old lead"}`),
		retrievalToolResponse("read", agenttools.ToolReadDocument, `{"id":"reserve-doc"}`),
		plainAnswerResponse("draft before new instructions"),
		retrievalToolResponse("new-search", agenttools.ToolSearchKnowledge, `{"query":"new required work"}`),
		plainAnswerResponse("new task verified"),
	}}}
	e := newTestEngine(t, model, withMaxIterations(12))
	e.now = clock.Now
	search := newResultSequenceTool(agenttools.ToolSearchKnowledge, func(int) map[string]any {
		return requiredReadReserveSearch().Result.Data
	})
	search.onCall = func(call int) {
		if call == 0 {
			clock.Advance(50 * time.Second)
		}
	}
	read := registerGenerationDefaultTools(e, search)[agenttools.ToolReadDocument]
	read.dataFor = func(int) map[string]any { return requiredReadReserveRead().Result.Data }
	read.onCall = func(int) { clock.Advance(50 * time.Second) }
	sink := &sequencedSteerSink{byPoll: map[int][]map[string]any{
		4: {steerEntry("natural-stop-steer", "new required work")},
	}}
	e.SetSteerSink(sink)
	state, err := e.executeLoop(context.Background(), &types.AgentState{}, "initial task",
		emptyMessages(), nil, "s", "m")
	require.NoError(t, err)
	require.Equal(t, []string{"new required work"}, sink.persisted)
	require.Equal(t, 5, model.ordinary)
	require.True(t, model.newInstructionSeen)
	require.Zero(t, model.decisions, "loop-end injection invalidates old credit before the next iteration")
	require.Zero(t, model.final)
	require.Equal(t, 2, search.count())
	require.Equal(t, 1, read.count())
	require.True(t, state.IsComplete)
	require.Equal(t, "new task verified", state.FinalAnswer)
}
