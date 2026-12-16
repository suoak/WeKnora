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
		wantGFM           bool
	}{
		// Valid raw HTML tags are skipped by the GFM bare-URL scanner; the
		// combined HTML tokenizer supplies the endpoint cleanly.
		{"single-quoted", `<a href='https://app.example/wiki/concept/a'>PRIVATE</a>`, "concept/a", false},
		{"unquoted", `<img src=https://app.example/wiki/concept/a alt=x>`, "concept/a", false},
		{"uppercase-attr", `<A HREF="https://app.example/wiki/concept/a">PRIVATE</A>`, "concept/a", false},
		{"boolean-before-href", `<a hidden href="https://app.example/wiki/concept/a">PRIVATE</a>`, "concept/a", false},
		{"comment", `<!-- https://app.example/wiki/concept/a -->`, "", false},
		{"block-unclosed-comment", `<!-- https://app.example/wiki/concept/a`, "", false},
		{"inline-unclosed-comment", `before <!-- https://app.example/wiki/concept/a`, "concept/a", true},
		{"declaration", `<!DOCTYPE https://app.example/wiki/concept/a>`, "", false},
		{"processing", `<?pi https://app.example/wiki/concept/a?>`, "", false},
		{"incomplete-tag", `before <a href="https://app.example/wiki/concept/a`, "concept/a", true},
		{"incomplete-pi", `before <?pi https://app.example/wiki/concept/a`, "concept/a", true},
		{"incomplete-cdata", `before <![CDATA[ https://app.example/wiki/concept/a`, "concept/a", true},
		// marked17.0.5 treats this as a malformed closing tag followed by a bare
		// URL. Its href and slug include the trailing '>'.
		{"malformed-closing-tag", `</a https://app.example/wiki/concept/a>`, "concept/a>", true},
		{"newline-in-tag", "<a href=\"\nhttps://app.example/wiki/concept/a\">PRIVATE</a>", "concept/a", false},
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
			if test.wantGFM {
				// A bare URL that marked would render after a malformed/unclosed
				// prefix is captured by the GFM lane.
				require.Len(t, gfm, 1)
				require.Equal(t, test.slug, gfm[0].slug)
			} else {
				// Valid raw HTML tag attributes are skipped by the GFM bare-URL
				// lane and extracted by the HTML tokenizer in wikiInteractiveURLLinks.
				require.Empty(t, gfm, "raw HTML attributes must not be rescanned as bare URLs")
			}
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
		Name          string   `json:"name"`
		Input         string   `json:"input"`
		ExpectedSlugs []string `json:"expected_slugs"`
	}
	require.NoError(t, json.Unmarshal(wikiMarkedHTMLInlineFixtures, &cases))
	require.Len(t, cases, 8)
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
				} else {
					require.NotContains(t, projected.Content, "https://app.example/wiki/concept/a")
				}
			}
			redacted, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
			require.NoError(t, err)
			if len(test.ExpectedSlugs) == 0 {
				require.Equal(t, test.Input, redacted.Content)
			} else {
				require.NotContains(t, redacted.Content, "concept/a")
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
	// Closed HTML tags longer than the 64 KiB per-tag cap are a bounded
	// fail-closed denial, never an unbounded scan.
	longTail := strings.Repeat("x", (64<<10)+1)
	for _, tooLong := range []string{
		`<a href="https://app.example/wiki/concept/a ` + longTail + `">`,
		`<a ` + longTail + `>`,
		`<?pi ` + longTail + `?>`,
		`<![CDATA[` + longTail + `]]>`,
		`<!-- ` + longTail + `-->`,
	} {
		links, err = wikiInteractiveURLLinks(ctx, tooLong, "kb")
		require.ErrorIs(t, err, ErrWikiMCPUnverified)
		require.Nil(t, links)
	}
	// A block-start unclosed comment consumes to EOF as raw HTML per marked
	// 17.0.5 without failing healthy long documents.
	links, err = wikiInteractiveURLLinks(ctx, `<!-- `+longTail+` https://app.example/wiki/concept/a`, "kb")
	require.NoError(t, err)
	require.Empty(t, links)
	// Cancellation is observed inside malformed-input scanning and discards
	// partial results.
	cancelled := &wikiDelayedCancel{Context: ctx}
	links, err = wikiInteractiveURLLinks(cancelled, strings.Repeat(`<a x="`, 1000), "kb")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, links)
}
