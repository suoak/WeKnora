package access

import (
	"context"
	"slices"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type webGraphDocuments map[string]*types.Knowledge

func (d webGraphDocuments) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if row := d[id]; row != nil {
		rowCopy := *row
		return &rowCopy, nil
	}
	return nil, ErrNotFound
}

type webGraphStore struct {
	interfaces.RetrieveGraphRepository
	graph *types.GraphData
	calls []types.NameSpace
}

func (r *webGraphStore) SearchNode(_ context.Context, namespace types.NameSpace, _ []string) (*types.GraphData, error) {
	r.calls = append(r.calls, namespace)
	return r.graph, nil
}

type webGraphChunkStore struct {
	interfaces.ChunkRepository
	rows []*types.Chunk
}

func (r webGraphChunkStore) ListChunksByIDOnly(_ context.Context, ids []string) ([]*types.Chunk, error) {
	var rows []*types.Chunk
	for _, row := range r.rows {
		if slices.Contains(ids, row.ID) {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func TestWebKnowledgeGraphRequiresFullSourceClosure(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	members.members["user-a"][0].Role = types.TenantRoleViewer
	ctx := webUserContext("user-a", 1, types.TenantRoleViewer)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "kb", TenantID: 1}
	policy := &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"allowed"}}}
	documents := webGraphDocuments{"allowed": {ID: "allowed", TenantID: 1, KnowledgeBaseID: kb.ID}}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb},
		webKBLookup{kb.ID: kb}, policy, documents)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	store := &webGraphStore{graph: &types.GraphData{
		Text: "uncertified graph text",
		Node: []*types.GraphNode{
			{Name: "allowed node", Chunks: []string{"allowed-chunk"}, Attributes: []string{"verified"}},
			{Name: "restricted mixed node", Chunks: []string{"allowed-chunk", "denied-chunk"}},
			{Name: "missing-source node"},
		},
		Relation: []*types.GraphRelation{{Node1: "allowed node", Node2: "restricted node", Type: "uncertified edge"}},
	}}
	chunks := webGraphChunkStore{rows: []*types.Chunk{{
		ID: "allowed-chunk", KnowledgeID: "allowed",
		KnowledgeBaseID: kb.ID, TenantID: 1, IsEnabled: true,
	}}}
	result, err := SearchWebKnowledgeGraph(ctx, store, chunks, types.NameSpace{KnowledgeBase: kb.ID}, []string{"node"})
	require.NoError(t, err)
	require.Len(t, store.calls, 1)
	require.Equal(t, "allowed", store.calls[0].Knowledge, "document ACL must narrow the graph query namespace")
	require.Len(t, result.Node, 1)
	require.Equal(t, "allowed node", result.Node[0].Name)
	require.Empty(t, result.Relation, "edge endpoints do not prove edge provenance")
	require.Empty(t, result.Text)
	_, err = SearchWebKnowledgeGraph(ctx, store, chunks, types.NameSpace{KnowledgeBase: "foreign"}, []string{"node"})
	require.ErrorIs(t, err, ErrForbidden)
	policy.selection.IDs = nil
	result, err = SearchWebKnowledgeGraph(ctx, store, chunks, types.NameSpace{KnowledgeBase: kb.ID}, []string{"node"})
	require.NoError(t, err)
	require.Empty(t, result.Node)
	require.Len(t, store.calls, 1, "empty document grants must not call the graph store")
}
