package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiInteractiveGFMSkipsRawHTMLAttributes(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	page := &types.WikiPage{
		KnowledgeBaseID: "kb", Slug: "concept/main",
		Content: `<a href="https://app.example/platform/knowledge-bases/kb?slug=concept%2Fa">PRIVATE_HTML<b>LABEL</b></a> ` +
			`<a href="https://app.example/wiki/concept/private-b" title="https://app.example/wiki/concept/private-title">PRIVATE_TITLE</a> ` +
			`<a href="https://external.example/wiki/concept/a">EXTERNAL_HTML</a>`,
	}
	gfm, err := wikiInteractiveGFMURLs(ctx, page.Content, page.KnowledgeBaseID)
	require.NoError(t, err)
	require.Empty(t, gfm, "URLs in raw HTML attributes are markup, not bare URLs")

	links, err := wikiInteractiveURLLinks(ctx, page.Content, page.KnowledgeBaseID)
	require.NoError(t, err)
	require.Len(t, links, 2)
	require.Equal(t, []string{"concept/a", "concept/private-b"},
		[]string{links[0].slug, links[1].slug})
	for _, link := range links {
		require.NotContains(t, link.slug, `"`, "attribute tail must not become a slug")
	}

	endpoints, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"concept/a", "concept/private-b"}, endpoints)

	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
		"concept/a": {KnowledgeBaseID: "kb", Slug: "concept/a"},
	})
	require.NoError(t, err)
	require.NotContains(t, projected.Content, "PRIVATE_")
	require.Contains(t, projected.Content, `<a href="https://external.example/wiki/concept/a">EXTERNAL_HTML</a>`)
}

func TestWikiInteractiveGFMMarkedTagTokenBoundary(t *testing.T) {
	cases := []struct {
		name, input, slug string
	}{
		{"single-quoted", `<a href='https://app.example/wiki/concept/a'>PRIVATE</a>`, "concept/a"},
		{"unquoted", `<img src=https://app.example/wiki/concept/a alt=x>`, "concept/a"},
		{"uppercase-attr", `<A HREF="https://app.example/wiki/concept/a">PRIVATE</A>`, "concept/a"},
		{"boolean-before-href", `<a hidden href="https://app.example/wiki/concept/a">PRIVATE</a>`, "concept/a"},
		{"comment", `<!-- https://app.example/wiki/concept/a -->`, ""},
		{"unclosed-comment", `<!-- https://app.example/wiki/concept/a`, ""},
		{"declaration", `<!DOCTYPE https://app.example/wiki/concept/a>`, ""},
		{"processing", `<?pi https://app.example/wiki/concept/a?>`, ""},
		{"closing-tag", `</a https://app.example/wiki/concept/a>`, ""},
		{"newline-in-tag", "<a href=\"\nhttps://app.example/wiki/concept/a\">PRIVATE</a>", "concept/a"},
	}
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			gfm, err := wikiInteractiveGFMURLs(ctx, test.input, "kb")
			require.NoError(t, err)
			require.Empty(t, gfm, "raw HTML tags are skipped by the bare URL scanner")

			links, err := wikiInteractiveURLLinks(ctx, test.input, "kb")
			require.NoError(t, err)
			want := 0
			if test.slug != "" {
				want = 1
			}
			require.Len(t, links, want)
			if want == 1 {
				require.Equal(t, test.slug, links[0].slug)
				require.NotContains(t, links[0].slug, `"`)
				require.NotContains(t, links[0].slug, "PRIVATE")
			}
		})
	}
}
