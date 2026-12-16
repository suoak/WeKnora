package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type wikiCancelAfter struct {
	context.Context
	calls int
	limit int
}

func (c *wikiCancelAfter) Err() error {
	c.calls++
	if c.calls >= c.limit {
		return context.Canceled
	}
	return nil
}

func TestWikiInteractiveGFMHTMLTagBoundsNonZeroOffsetAndWhitespace(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	longTail := strings.Repeat("x", (64<<10)+1)
	longSpaces := strings.Repeat(" ", (64<<10)+1)
	// Offset > 64 KiB catches relative-vs-absolute (pos vs pos-start) bugs.
	offsetPrefix := strings.Repeat("p ", 35000)

	cases := []struct {
		name string
		tag  string
	}{
		{"quoted-attr", `<a href="https://app.example/wiki/concept/a ` + longTail + `">`},
		{"open-tag-name", `<` + longTail + `>`},
		{"open-tag-leading-space", `<a` + longSpaces + `>`},
		{"open-tag-attr-name", `<a ` + longTail + `>`},
		{"open-tag-space-before-eq", `<a x` + longSpaces + `=1>`},
		{"open-tag-space-after-eq", `<a x=` + longSpaces + `1>`},
		{"open-tag-unquoted-val", `<a x=` + longTail + `>`},
		{"close-tag-name", `</` + longTail + `>`},
		{"close-tag-trailing-space", `</a` + longSpaces + `>`},
		{"declaration-name", `<!` + longTail + ` x>`},
		{"declaration-body", `<!DOCTYPE ` + longTail + `>`},
		{"processing-instruction", `<?pi ` + longTail + `?>`},
		{"cdata", `<![CDATA[` + longTail + `]]>`},
		{"closed-comment", `<!-- ` + longTail + `-->`},
	}

	for _, offset := range []struct {
		name   string
		prefix string
	}{
		{"offset-0", ""},
		{"offset-gt-64k", "https://app.example/wiki/concept/before " + offsetPrefix},
	} {
		for _, tc := range cases {
			t.Run(offset.name+"/"+tc.name, func(t *testing.T) {
				links, err := wikiInteractiveURLLinks(ctx, offset.prefix+tc.tag, "kb")
				require.ErrorIs(t, err, ErrWikiMCPUnverified)
				require.Nil(t, links, "partial links must be discarded on tag bound denial")
			})
		}
	}
}

func TestWikiInteractiveGFMHTMLUnclosedPrefixesPreserveHealthyLongProse(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	longProse := strings.Repeat("Healthy prose sentence, with punctuation. ", 2000)
	longSpaces := strings.Repeat(" ", (64<<10)+1)
	external := "https://external.example/wiki/concept/a"
	internal := "https://app.example/wiki/concept/a"

	// Unclosed inline prefixes with no closing delimiter must NOT trip the
	// 64 KiB per-tag cap on unrelated >64 KiB healthy prose, and must still
	// catch rendered internal bare URLs while preserving external URLs.
	cases := []struct {
		name  string
		input string
	}{
		{"inline-unclosed-comment", "before <!-- " + longProse + " " + external + " " + internal},
		{"inline-unclosed-comment-later-html", "before <!-- " + longProse + " " + external + " " + internal + " <span>ok</span>"},
		{"inline-unclosed-pi", "before <?pi " + longProse + " " + external + " " + internal},
		{"inline-unclosed-pi-later-html", "before <?pi " + longProse + " " + external + " " + internal + " <span>ok</span>"},
		{"inline-unclosed-cdata", "before <![CDATA[ " + longProse + " " + external + " " + internal},
		{"inline-unclosed-cdata-later-html", "before <![CDATA[ " + longProse + " " + external + " " + internal + " <span>ok</span>"},
		{"inline-unclosed-declaration", "before <!DOCTYPE " + longProse + " " + external + " " + internal},
		{"inline-unclosed-open-tag-quote", `before <a href="` + internal + " " + external + " " + longProse},
		{"inline-unclosed-open-tag-quote-later-html", `before <a href="` + internal + " " + external + " " + longProse + " <span>ok</span>"},
		{"inline-unclosed-open-tag-plain", "before <a " + longProse + " " + external + " " + internal},
		{"inline-unclosed-open-tag-long-space-no-gt", "before <a " + longSpaces + " Healthy prose sentence, with punctuation. " + external + " " + internal},
		{"inline-unclosed-close-tag-long-space-no-gt", "before </a " + longSpaces + " Healthy prose sentence, with punctuation. " + external + " " + internal},
		{"inline-unclosed-open-tag-quoted-with-gt-no-close-gt", `before <a href="` + internal + " 2 > 1 " + external + " " + longProse + `" tail`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			links, err := wikiInteractiveURLLinks(ctx, tc.input, "kb")
			require.NoError(t, err)
			require.Len(t, links, 1)
			require.Equal(t, "concept/a", links[0].slug)

			page := &types.WikiPage{KnowledgeBaseID: "kb", Slug: "concept/own", Content: tc.input}
			allowed, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
				"concept/a": {KnowledgeBaseID: "kb", Slug: "concept/a"},
			})
			require.NoError(t, err)
			require.Equal(t, tc.input, allowed.Content)

			redacted, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
			require.NoError(t, err)
			require.NotContains(t, redacted.Content, internal)
			require.Contains(t, redacted.Content, external)
			require.Contains(t, redacted.Content, "Healthy prose sentence, with punctuation.")
		})
	}

	// Block-start unclosed comments at offset 0 and after newline + 0..3 spaces
	// at nonzero offset > 64 KiB stay raw HTML to EOF without failing.
	offsetPrefix := strings.Repeat("p ", 35000)
	for _, block := range []struct {
		name  string
		input string
	}{
		{"block-comment-offset-0", "<!-- " + longProse + " " + internal},
		{"block-comment-nonzero-indented-3", offsetPrefix + "\n   <!-- " + longProse + " " + internal},
	} {
		t.Run(block.name, func(t *testing.T) {
			links, err := wikiInteractiveURLLinks(ctx, block.input, "kb")
			require.NoError(t, err)
			require.Empty(t, links)
		})
	}
}

func TestWikiInteractiveGFMHTMLRepeatedMalformedPrefixesAndWhitespaceCancellation(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	internal := "https://app.example/wiki/concept/a"

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"repeated-inline-comments", "before " + strings.Repeat("<!-- ", 200) + internal},
		{"repeated-pi", "before " + strings.Repeat("<?pi ", 200) + internal},
		{"repeated-cdata", "before " + strings.Repeat("<![CDATA[", 200) + internal},
		{"repeated-open-tag-quotes", "before " + strings.Repeat(`<a x="`, 200) + internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			links, err := wikiInteractiveURLLinks(ctx, tc.input, "kb")
			require.NoError(t, err)
			require.Len(t, links, 1)
			require.Equal(t, "concept/a", links[0].slug)
		})
	}

	// Cancellation inside long whitespace loops (pre-'=', post-'=', and
	// closing tag) must be observed promptly and discard preceding links.
	spaceBlock := strings.Repeat(" ", 60000)
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"space-before-eq", internal + " <a x" + spaceBlock + "=1>"},
		{"space-after-eq", internal + " <a x=" + spaceBlock + "1>"},
		{"close-tag-space", internal + " </a" + spaceBlock + ">"},
	} {
		t.Run("cancel/"+tc.name, func(t *testing.T) {
			cancelled := &wikiCancelAfter{Context: ctx, limit: 300}
			links, err := wikiInteractiveURLLinks(cancelled, tc.input, "kb")
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, links, "no partial link may survive cancellation")
		})
	}
}
