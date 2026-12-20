package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type indexFailureWiki struct {
	*fakeWikiPageService
	failure error
}

func (s *indexFailureWiki) GetIndexView(
	context.Context, string, []string, int, string,
) (*types.WikiIndexResponse, error) {
	return nil, s.failure
}

func TestWikiReadIndexNeverFallsBackAfterOperationalFailure(t *testing.T) {
	dependency := errors.New("index dependency")
	page := newTestWikiPage("kb", "index")
	page.PageType = types.WikiPageTypeIndex
	page.Content = "OLD_INDEX_MUST_NOT_FALL_BACK"
	s := &indexFailureWiki{fakeWikiPageService: &fakeWikiPageService{pages: map[string]*types.WikiPage{
		wikiPageKey("kb", "index"): page,
	}}, failure: dependency}
	tool := NewWikiReadPageTool(s, nil, NewWikiScopesFromKBIDs([]string{"kb"}), nil)
	result, err := tool.Execute(context.Background(), json.RawMessage(`{"slug":"index"}`))
	require.ErrorIs(t, err, dependency)
	require.Nil(t, result)
}
