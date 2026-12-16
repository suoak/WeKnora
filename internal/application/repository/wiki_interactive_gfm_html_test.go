package repository

import (
	"context"
	_ "embed"
	"encoding/json"
	"strings"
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
	require.Contains(t, projected.Content, "PRIVATE_HTML", "the allowed concept/a anchor label is preserved")
	require.NotContains(t, projected.Content, "PRIVATE_TITLE", "the disallowed anchor attribute/tail is redacted")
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
		{"block-unclosed-comment", `<!-- https://app.example/wiki/concept/a`, ""},
		{"inline-unclosed-comment", `before <!-- https://app.example/wiki/concept/a`, "concept/a"},
		{"declaration", `<!DOCTYPE https://app.example/wiki/concept/a>`, ""},
		{"processing", `<?pi https://app.example/wiki/concept/a?>`, ""},
		{"incomplete-tag", `before <a href="https://app.example/wiki/concept/a`, "concept/a"},
		{"incomplete-pi", `before <?pi https://app.example/wiki/concept/a`, "concept/a"},
		{"incomplete-cdata", `before <![CDATA[ https://app.example/wiki/concept/a`, "concept/a"},
		// marked17.0.5 treats this as a malformed closing tag followed by a bare
		// URL. Its href and slug include the trailing '>'.
		{"malformed-closing-tag", `</a https://app.example/wiki/concept/a>`, "concept/a>"},
		{"newline-in-tag", "<a href=\"\nhttps://app.example/wiki/concept/a\">PRIVATE</a>", "concept/a"},
	}
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			gfm, err := wikiInteractiveGFMURLs(ctx, test.input, "kb")
			require.NoError(t, err)
			links, err := wikiInteractiveURLLinks(ctx, test.input, "kb")
			require.NoError(t, err)
			if test.slug == "" {
				require.Empty(t, gfm, "raw HTML tags are skipped by the bare URL scanner")
				require.Empty(t, links)
				return
			}
			// A bare URL that marked would render is captured by the GFM lane;
			// the exact slug range must include no attribute-quote tail.
			require.NotEmpty(t, gfm)
			require.Len(t, links, 1)
			require.Equal(t, test.slug, links[0].slug)
			require.NotContains(t, links[0].slug, `"`)
		})
	}
}

//go:embed testdata/wiki_marked_html_inline_17_0_5.json
var wikiMarkedHTMLInlineFixtures []byte

func TestWikiInteractivePinnedMarkedHTMLInlineFixtures(t *testing.T) {
	var cases []struct {
		Name          string
		Input         string
		ExpectedSlugs []string
	}
	require.NoError(t, json.Unmarshal(wikiMarkedHTMLInlineFixtures, &cases))
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			page := &types.WikiPage{KnowledgeBaseID: "kb", Slug: "concept/own", Content: test.Input}
			slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
			require.NoError(t, err)
			require.ElementsMatch(t, test.ExpectedSlugs, slugs)
			links, err := wikiInteractiveURLLinks(ctx, test.Input, "kb")
			require.NoError(t, err)
			require.Len(t, links, len(test.ExpectedSlugs))
			projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
				"concept/a": {KnowledgeBaseID: "kb", Slug: "concept/a"},
			})
			require.NoError(t, err)
			for _, slug := range test.ExpectedSlugs {
				if slug == "concept/a" {
					require.Contains(t, projected.Content, "https://app.example/wiki/concept/a")
				}
			}
		})
	}
}

func TestWikiInteractiveGFMHTMLTagBoundsAndCancellation(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	// Repeated unclosed prefixes must stay linear and not exhaust the work
	// budget or return partial results.
	malformed := strings.Repeat(`<a x="`, 200)
	links, err := wikiInteractiveURLLinks(ctx, malformed, "kb")
	require.NoError(t, err)
	require.Empty(t, links)
	// Unclosed tags longer than the per-tag cap are a bounded denial, not an
	// unbounded scan.
	longTail := strings.Repeat("x", (64<<10)+1)
	for _, tooLong := range []string{
		`<a href="https://app.example/wiki/concept/a ` + longTail + `"`,
		`<a ` + longTail + ``,
		`<?pi ` + longTail,
		`<![CDATA[` + longTail,
		`<!-- ` + longTail,
	} {
		_, err = wikiInteractiveURLLinks(ctx, tooLong, "kb")
		require.ErrorIs(t, err, ErrWikiMCPUnverified)
	}
	// Cancellation is observed inside malformed-input scanning and discards
	// partial results.
	cancelled := &wikiDelayedCancel{Context: ctx}
	links, err = wikiInteractiveURLLinks(cancelled, strings.Repeat(`<a x="`, 1000), "kb")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, links)
}
