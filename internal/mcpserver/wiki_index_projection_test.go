package mcpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type indexProjectionWiki struct {
	interfaces.WikiPageService
	marked bool
	err    error
}

func (s *indexProjectionWiki) GetIndexView(
	ctx context.Context, _ string, _ []string, _ int, _ string,
) (*types.WikiIndexResponse, error) {
	s.marked = repository.WikiInteractiveReadActive(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &types.WikiIndexResponse{Intro: "CURRENT_SAFE_INDEX"}, s.err
}

func TestWikiIndexUsesInteractiveAuthorityAndReportsDependency(t *testing.T) {
	for _, failure := range []bool{false, true} {
		kb := &types.KnowledgeBase{
			ID: "kb", TenantID: 1, Type: "document", IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
		}
		s := newScopeTestServer(kb)
		wiki := &indexProjectionWiki{}
		if failure {
			wiki.err = errors.New("index dependency")
		}
		s.wikiService = wiki
		ep := &types.MCPEndpoint{ID: "ep", TenantID: 1, KnowledgeBaseIDs: types.StringArray{"kb"}}
		result, err := s.handleWikiIndex(mcpCallContext(1, ep), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Arguments: map[string]any{"knowledge_base_id": "kb"}},
		})
		require.NoError(t, err)
		require.True(t, wiki.marked)
		require.Equal(t, failure, result.IsError)
	}
}
