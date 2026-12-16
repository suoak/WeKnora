package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAssetWikiInteractiveURLFormsAndExternalPreservation(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	page := &types.WikiPage{
		KnowledgeBaseID: "kb", Slug: "concept/main", Content: `[PRIVATE_REL](wiki/concept/a) ` +
			`[PRIVATE_FULL](https://app.example/api/v1/knowledgebase/kb/wiki/pages/concept/a) ` +
			`<a href="https://app.example/platform/knowledge-bases/kb?slug=concept%2Fa">PRIVATE_HTML<b>LABEL</b></a> ` +
			`[HEALTHY](/api/v1/knowledgebase/kb/wiki/pages/concept/b) ` +
			`<a href="/wiki/concept/b">HEALTHY_HTML</a> ` +
			`[EXTERNAL](https://en.wikipedia.org/wiki/Quartz) ` +
			`[EXTERNAL_APP_SHAPE](https://other.example/wiki/concept/a)`,
	}
	original := wikiDigest(page)
	endpoints, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"concept/a", "concept/b"}, endpoints)
	visible := map[string]*types.WikiPage{"concept/b": {KnowledgeBaseID: "kb", Slug: "concept/b"}}
	result, err := ProjectWikiPageEndpointsInContext(ctx, page, visible)
	require.NoError(t, err)
	require.NotContains(t, result.Content, "PRIVATE_")
	require.Contains(t, result.Content, "HEALTHY_HTML")
	require.Contains(t, result.Content, "[HEALTHY](/api/v1/knowledgebase/kb/wiki/pages/concept/b)")
	require.Contains(t, result.Content, "[EXTERNAL](https://en.wikipedia.org/wiki/Quartz)")
	require.Contains(t, result.Content, "EXTERNAL_APP_SHAPE")
	require.Equal(t, original, wikiDigest(page))
}

func TestAssetWikiInteractiveURLNeverBorrowsForeignKB(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	page := &types.WikiPage{
		KnowledgeBaseID: "kb", Content: `[PRIVATE_OTHER](/api/v1/knowledgebase/other/wiki/pages/concept/b)`,
	}
	result, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
		"concept/b": {KnowledgeBaseID: "kb", Slug: "concept/b"},
	})
	require.NoError(t, err)
	require.Empty(t, result.Content)
}

func TestAssetWikiInteractiveReferenceLinksDoNotLeakDefinitionsOrLabels(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	content := "[PRIVATE_LABEL][a] [a][] [a] [HEALTHY][b] [EXTERNAL][x]\n\n" +
		"[a]: https://app.example/wiki/concept/a\n[b]: /wiki/concept/b\n[x]: https://en.wikipedia.org/wiki/Quartz\n"
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: content}
	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
		"concept/b": {KnowledgeBaseID: "kb", Slug: "concept/b"},
	})
	require.NoError(t, err)
	require.NotContains(t, projected.Content, "PRIVATE")
	require.NotContains(t, projected.Content, "[a]")
	require.NotContains(t, projected.Content, "concept/a")
	require.Contains(t, projected.Content, "[HEALTHY][b]")
	require.Contains(t, projected.Content, "[b]: /wiki/concept/b")
	require.Contains(t, projected.Content, "[EXTERNAL][x]")
	require.Contains(t, projected.Content, "https://en.wikipedia.org/wiki/Quartz")
}
