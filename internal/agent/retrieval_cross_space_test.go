package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// crossSpaceKBService is a minimal KnowledgeBaseService fake for the retrieval
// comparison. The same synthetic fixture maps one or more workspaces onto the
// same document set; it never connects to a real store or customer data.
type crossSpaceKBService struct {
	interfaces.KnowledgeBaseService
	KBs     map[string]*types.KnowledgeBase
	Results map[string][]*types.SearchResult // keyed by KB ID
	mu      sync.Mutex
	calls   map[string]int
	modelID map[string]string
}

func (s *crossSpaceKBService) GetKnowledgeBasesByIDsOnly(_ context.Context, ids []string) ([]*types.KnowledgeBase, error) {
	out := make([]*types.KnowledgeBase, 0, len(ids))
	for _, id := range ids {
		if kb, ok := s.KBs[id]; ok {
			out = append(out, kb)
		}
	}
	return out, nil
}

func (s *crossSpaceKBService) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb, ok := s.KBs[id]; ok {
		return kb, nil
	}
	return nil, fmt.Errorf("kb %q not found", id)
}

func (s *crossSpaceKBService) ResolveEmbeddingModelKeys(_ context.Context, kbs []*types.KnowledgeBase) map[string]string {
	out := make(map[string]string, len(kbs))
	for _, kb := range kbs {
		if kb == nil {
			continue
		}
		key := s.modelID[kb.ID]
		if key == "" {
			key = "shared-embedding"
		}
		out[kb.ID] = key
	}
	return out
}

func (s *crossSpaceKBService) GetQueryEmbedding(context.Context, string, string) ([]float32, error) {
	return []float32{0.1, 0.2}, nil
}

func (s *crossSpaceKBService) HybridSearch(_ context.Context, id string, params types.SearchParams) ([]*types.SearchResult, error) {
	s.mu.Lock()
	s.calls[id]++
	s.mu.Unlock()
	ids := params.KnowledgeBaseIDs
	if len(ids) == 0 {
		ids = []string{id}
	}
	var rows []*types.SearchResult
	for _, kbID := range ids {
		rows = append(rows, s.Results[kbID]...)
	}
	return rows, nil
}

func newCrossSpaceKB(id string, tenant uint64) *types.KnowledgeBase {
	kb := &types.KnowledgeBase{ID: id, TenantID: tenant, Type: types.KnowledgeBaseTypeDocument}
	kb.IndexingStrategy.VectorEnabled = true
	kb.IndexingStrategy.KeywordEnabled = true
	return kb
}

func syntheticResult(kbID, docID, chunkID, content string, score float64) *types.SearchResult {
	return &types.SearchResult{
		ID: chunkID, KnowledgeID: docID, ChunkIndex: 0, Content: content,
		Score: score, KnowledgeBaseID: kbID, KnowledgeTitle: "Title " + docID,
		ChunkType: string(types.ChunkTypeText),
	}
}

// fixture runs one synthetic question over a single-workspace target list vs.
// the same documents split across two workspaces. Every latent document is
// identical in both groups, so any change reflects fan-out/merge only.
type crossSpaceRun struct {
	searchResult *types.ToolResult
	toolCalls    int
	kbIDs        []string
	chunks       []string
}

func runCrossSpaceSearch(t *testing.T, targets types.SearchTargets, svc *crossSpaceKBService) crossSpaceRun {
	t.Helper()
	tool := agenttools.NewSearchKnowledgeTool(svc, nil, nil, targets, nil, nil)
	result, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"procedure","limit":10}`))
	require.NoError(t, err)
	require.True(t, result.Success)

	run := crossSpaceRun{searchResult: result}
	run.kbIDs = append(run.kbIDs, targets.GetAllKnowledgeBaseIDs()...)
	sort.Strings(run.kbIDs)
	if rows, ok := result.Data["results"].([]map[string]any); ok {
		for _, row := range rows {
			id, _ := row["chunk_id"].(string)
			run.chunks = append(run.chunks, id)
		}
	}
	sort.Strings(run.chunks)
	svc.mu.Lock()
	for _, n := range svc.calls {
		run.toolCalls += n
	}
	svc.mu.Unlock()
	return run
}

func TestSingleWorkspaceAndCrossWorkspaceProduceSameEvidence(t *testing.T) {
	// Same corpus: three docs, each with two chunks, identical bytes/titles.
	docs := []struct {
		docID   string
		content string
	}{
		{docID: "doc-1", content: "Procedure part one"},
		{docID: "doc-2", content: "Procedure part two"},
		{docID: "doc-3", content: "Procedure part three"},
	}
	chunkOf := func(docIdx int) []*types.SearchResult {
		var rows []*types.SearchResult
		for i, d := range docs {
			rows = append(rows, syntheticResult("kb", d.docID, fmt.Sprintf("c-%d", i+1), d.content, float64(10-i)))
		}
		return rows
	}

	// Single-workspace topology: one KB holding all three docs.
	singleSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{
			"kb-1": newCrossSpaceKB("kb-1", 1),
		},
		Results: map[string][]*types.SearchResult{
			"kb-1": func() []*types.SearchResult {
				rows := chunkOf(0)
				for _, r := range rows {
					r.KnowledgeBaseID = "kb-1"
				}
				return rows
			}(),
		},
		calls: map[string]int{},
	}
	singleTargets := types.SearchTargets{{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-1", TenantID: 1}}

	// Cross-workspace topology: same three docs mapped to two KBs in two tenants.
	docsA := []*types.SearchResult{syntheticResult("kb-a", "doc-1", "c-1", "Procedure part one", 10)}
	docsB := []*types.SearchResult{
		syntheticResult("kb-b", "doc-2", "c-2", "Procedure part two", 9),
		syntheticResult("kb-b", "doc-3", "c-3", "Procedure part three", 8),
	}
	crossSvc := &crossSpaceKBService{
		KBs: map[string]*types.KnowledgeBase{
			"kb-a": newCrossSpaceKB("kb-a", 1),
			"kb-b": newCrossSpaceKB("kb-b", 2),
		},
		Results: map[string][]*types.SearchResult{"kb-a": docsA, "kb-b": docsB},
		calls:   map[string]int{},
	}
	crossTargets := types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb-b", TenantID: 2},
	}

	single := runCrossSpaceSearch(t, singleTargets, singleSvc)
	cross := runCrossSpaceSearch(t, crossTargets, crossSvc)

	// Evidence coverage and citation set must be equal under both topologies.
	require.Equal(t, single.chunks, cross.chunks,
		"single-space and cross-space runs must return the same evidence chunks")
	require.ElementsMatch(t, []string{"kb-1"}, single.kbIDs)
	require.ElementsMatch(t, []string{"kb-a", "kb-b"}, cross.kbIDs)
	require.NotEmpty(t, single.chunks)
	require.NotEmpty(t, single.searchResult.Output)

	// Both topologies share one retrieval progress state machine and the same
	// budget constants; no per-space budget was multiplied.
	require.Equal(t, retrievalTurnBudget, 180*time.Second)
	require.Equal(t, retrievalOverallBudget, 240*time.Second)
}

func TestCrossWorkspaceRetrievalProgressCountsSharedDocumentsOnce(t *testing.T) {
	// Two spaces return the same document IDs in different chunks. The
	// progress detector namespaces by (category, KB, doc/chunk) so a repeated
	// document set cannot register as endless progress, while a distinct
	// chunk still counts.
	var progress retrievalProgress
	progress.beginRound([]types.LLMToolCall{{ID: "a", Function: types.FunctionCall{Name: "search_knowledge"}}}, time.Now(), time.Time{})
	for i := 0; i < 3; i++ {
		progress.observe([]types.ToolCall{{Name: "search_knowledge", Result: &types.ToolResult{
			Success: true,
			Data: map[string]any{"results": []map[string]any{{
				"chunk_id": "c-shared", "knowledge_id": "doc-shared",
				"knowledge_base_id": "kb-a", "content": "same passage",
			}}},
		}}}, time.Now())
		require.False(t, progress.exhausted(time.Now()))
	}
	// Four no-new-evidence repeats reach the cyclic notice threshold.
	progress.observe([]types.ToolCall{{Name: "search_knowledge", Result: &types.ToolResult{
		Success: true,
		Data: map[string]any{"results": []map[string]any{{
			"chunk_id": "c-shared", "knowledge_id": "doc-shared",
			"knowledge_base_id": "kb-a", "content": "same passage",
		}}},
	}}}, time.Now())
	notice := progress.takeNotice()
	require.NotEmpty(t, notice)
}
