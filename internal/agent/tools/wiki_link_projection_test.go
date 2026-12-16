package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiReadPageDeniesLinksBeforeSeenCapAndRegistration(t *testing.T) {
	for _, mode := range []string{"seen", "cap", "search", "operational", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			main := newTestWikiPage("kb-1", "concept/main")
			main.Content = "Current B [[concept/private-a|PRIVATE_A_LABEL]] [[concept/healthy-b]]"
			main.InLinks = types.StringArray{"concept/healthy-b", "concept/private-a"}
			main.OutLinks = types.StringArray{"concept/private-a", "concept/healthy-b"}
			healthy := newTestWikiPage("kb-1", "concept/healthy-b")
			healthy.Summary = "HEALTHY_B_SUMMARY"
			fake := &fakeWikiPageService{pages: map[string]*types.WikiPage{
				wikiPageKey("kb-1", main.Slug): main, wikiPageKey("kb-1", healthy.Slug): healthy,
			}, getErrors: map[string]error{
				wikiPageKey("kb-1", "concept/private-a"): types.ErrAssetNotVisible,
			}, searchResults: map[string][]*types.WikiPage{"kb-1": {main}}}
			if mode == "cap" {
				main.InLinks = nil
				for i := 0; i < wikiMaxLinkSummaries+1; i++ {
					slug := fmt.Sprintf("concept/healthy-%d", i)
					fake.pages[wikiPageKey("kb-1", slug)] = newTestWikiPage("kb-1", slug)
					main.InLinks = append(main.InLinks, slug)
				}
				main.InLinks = append(main.InLinks, "concept/private-a")
			}
			dependency := errors.New("dependency down")
			if mode == "operational" {
				fake.getErrors[wikiPageKey("kb-1", "concept/private-a")] = errors.Join(
					types.ErrAssetNotVisible, dependency,
				)
			}
			ctx := context.Background()
			if mode == "canceled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			tool := NewWikiReadPageTool(fake, nil, NewWikiScopesFromKBIDs([]string{"kb-1"}), NewWikiRouteResolver())
			tool.(*wikiReadPageTool).seenLinks[seenLinkKey("kb-1", "concept/private-a")] = true
			tool.(*wikiReadPageTool).seenLinks[seenLinkKey("kb-1", healthy.Slug)] = true
			var result *types.ToolResult
			var err error
			if mode == "search" {
				search := NewWikiSearchTool(fake, nil, NewWikiScopesFromKBIDs([]string{"kb-1"}), NewWikiRouteResolver())
				result, err = search.Execute(ctx, json.RawMessage(`{"query":"current"}`))
			} else {
				result, err = tool.Execute(ctx, json.RawMessage(`{"slug":"concept/main"}`))
			}
			if mode == "operational" {
				require.ErrorIs(t, err, dependency)
				require.Nil(t, result)
				return
			}
			if mode == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			require.NoError(t, err)
			encoded, err := json.Marshal(result)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "concept/private-a")
			require.NotContains(t, string(encoded), "PRIVATE_A_LABEL")
			require.Contains(t, string(encoded), "concept/healthy-b")
			require.Contains(t, main.Content, "PRIVATE_A_LABEL", "cached original remains untouched")
			require.Contains(t, fake.getCalls, wikiPageKey("kb-1", "concept/private-a"), "seen/cap is never authority")
		})
	}
}

func TestWikiLinkScopeDenialPreservesDependency(t *testing.T) {
	require.True(t, wikiToolLinkScopeDenied(access.ErrForbidden))
	require.False(t, wikiToolLinkScopeDenied(errors.Join(access.ErrForbidden, errors.New("dependency"))))
	require.False(t, wikiToolLinkScopeDenied(context.Canceled))
}
