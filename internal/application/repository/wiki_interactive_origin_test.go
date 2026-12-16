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

//go:embed testdata/wiki_interactive_origin_cases.json
var wikiInteractiveOriginCases []byte

//go:embed testdata/wiki_origin_renderers.json
var wikiOriginRendererCases []byte

//go:embed testdata/wiki_interactive_origin_review_cases.json
var wikiInteractiveOriginReviewCases []byte

//go:embed testdata/wiki_origin_review_renderers.json
var wikiOriginReviewRendererCases []byte

type wikiOriginCase struct {
	Index  int    `json:"index"`
	Base   string `json:"base"`
	Href   string `json:"href"`
	Valid  bool   `json:"valid"`
	Same   bool   `json:"same"`
	Origin string `json:"origin"`
}

func TestWikiInteractiveOriginReferenceDifferential(t *testing.T) {
	var cases []wikiOriginCase
	require.NoError(t, json.Unmarshal(wikiInteractiveOriginCases, &cases))
	require.Len(t, cases, 25)
	for _, test := range cases {
		t.Run(strings.Join([]string{test.Base, test.Href}, " "), func(t *testing.T) {
			base, err := wikiCanonicalOrigin(test.Base)
			require.NoError(t, err)
			require.NotEmpty(t, base)
			var actual string
			var actualErr error
			if strings.HasPrefix(test.Href, "//") {
				colon := strings.IndexByte(base, ':')
				require.Greater(t, colon, 0)
				actual, actualErr = wikiCanonicalOriginWithScheme(test.Href, base[:colon])
			} else {
				actual, actualErr = wikiCanonicalOrigin(test.Href)
			}
			if !test.Valid {
				require.ErrorIs(t, actualErr, ErrWikiInteractiveOrigin)
				require.Empty(t, actual)
				require.NotContains(t, actualErr.Error(), test.Href)
				require.Equal(t, "", wikiLinkOrigin(test.Href))
				return
			}
			require.NoError(t, actualErr)
			require.Equal(t, test.Origin, actual)
			require.Equal(t, test.Same, base == actual)
			if !strings.HasPrefix(test.Href, "//") {
				require.Equal(t, actual, wikiLinkOrigin(test.Href))
			}
		})
	}
}

func TestWikiInteractiveOriginRejectsAmbiguousAsWholeReadError(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	for _, test := range []struct {
		name    string
		content string
	}{
		{"inline-port-overflow", "[PRIVATE](https://example.com:65536/wiki/concept/private-a)"},
		{"inline-malformed-percent-host", "[PRIVATE](https://%zz.example/wiki/concept/private-a)"},
		{"autolink-malformed-percent-host", "<https://%zz.example/wiki/concept/private-a>"},
		{"reference-malformed-percent-host", "[PRIVATE][r]\n\n[r]: https://%zz.example/wiki/concept/private-a\n"},
		{"bare-decimal-ipv4-overflow", "https://4294967296/wiki/concept/private-a"},
		{"html-ipv6-zone", `<a href="http://[::1%25lo]/wiki/concept/private-a">PRIVATE</a>`},
		{"html-percent-encoded-ipv6-brackets", "<a href='http://%5B::1%5D/wiki/concept/private-a'>PRIVATE</a>"},
		{"html-huge-hex-host", "<a href='http://0x100000000/wiki/concept/private-a'>PRIVATE</a>"},
		{"wiki-token-plus-malformed-url", "[[concept/healthy-b]] [PRIVATE](https://%zz.example/wiki/concept/private-a)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := &types.WikiPage{KnowledgeBaseID: "kb", Content: test.content}
			slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.Nil(t, slugs)
			projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
				"concept/healthy-b": {KnowledgeBaseID: "kb", Slug: "concept/healthy-b"},
			})
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.Nil(t, projected)
			has, err := WikiHasInternalLink(ctx, "kb", test.content)
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.False(t, has)
		})
	}
	// Unrelated valid external links remain unchanged, even with app-shaped paths.
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: "[EXTERNAL](https://other.example/wiki/concept/private-a)"}
	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
	require.NoError(t, err)
	require.Equal(t, page.Content, projected.Content)
}

func TestWikiInteractiveOriginLiteralUnmarkedMalformedBareHostStaysLiteral(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	// marked 17.0.5 bare URL host-start requires ASCII letters/digits/hyphens,
	// so this malformed host is rendered as literal text, not a rendered link.
	// It must not turn the whole read into an error or be broadly rewritten.
	content := "https://app.example/wiki/concept/healthy-b https://%zz.example/wiki/concept/private-a"
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: content}
	slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
	require.NoError(t, err)
	require.Equal(t, []string{"concept/healthy-b"}, slugs)
	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
		"concept/healthy-b": {KnowledgeBaseID: "kb", Slug: "concept/healthy-b"},
	})
	require.NoError(t, err)
	require.Equal(t, content, projected.Content)
	has, err := WikiHasInternalLink(ctx, "kb", content)
	require.NoError(t, err)
	require.True(t, has)
}

func TestWikiInteractiveOriginSchemeRelativeBackslashPortAndNoOriginValidation(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	own := "<a href='//app.example:443\\wiki\\concept\\private-a'>PRIVATE</a>"
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: own}
	slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
	require.NoError(t, err)
	require.Equal(t, []string{"concept/private-a"}, slugs)
	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
	require.NoError(t, err)
	require.NotContains(t, projected.Content, "PRIVATE")
	require.NotContains(t, projected.Content, "private-a")

	noOrigin := WithWikiInteractiveRead(context.Background())
	malformed := "[PRIVATE](//%zz.example/wiki/concept/private-a)"
	_, err = ProjectWikiPageEndpointsInContext(noOrigin, &types.WikiPage{KnowledgeBaseID: "kb", Content: malformed}, nil)
	require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
	_, err = wikiInteractiveURLLinks(noOrigin, malformed, "kb")
	require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
	badPort := "<a href='//example.com:65536\\wiki\\concept\\private-a'>PRIVATE</a>"
	_, err = ProjectWikiPageEndpointsInContext(noOrigin, &types.WikiPage{KnowledgeBaseID: "kb", Content: badPort}, nil)
	require.ErrorIs(t, err, ErrWikiInteractiveOrigin)

	// A valid scheme-relative URL without configured origins keeps the existing
	// same-application path classification.
	valid := "[PRIVATE](//example.com/wiki/concept/private-a)"
	projected, err = ProjectWikiPageEndpointsInContext(noOrigin, &types.WikiPage{KnowledgeBaseID: "kb", Content: valid}, nil)
	require.NoError(t, err)
	require.Empty(t, projected.Content)
}

func TestWikiInteractiveOriginNumericHostAndPercentEncodedIPv6(t *testing.T) {
	zero, err := wikiCanonicalOrigin("http://0x/wiki/concept/x")
	require.NoError(t, err)
	require.Equal(t, "http://0.0.0.0", zero)
	zeroUpper, err := wikiCanonicalOrigin("http://0X/wiki/concept/x")
	require.NoError(t, err)
	require.Equal(t, "http://0.0.0.0", zeroUpper)
	maximum, err := wikiCanonicalOrigin("http://0xffffffff/wiki/concept/x")
	require.NoError(t, err)
	require.Equal(t, "http://255.255.255.255", maximum)
	numericTrailingDot, err := wikiCanonicalOrigin("http://127.0.0.1./wiki/concept/x")
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1", numericTrailingDot)

	for _, test := range []struct {
		name string
		raw  string
	}{
		{"huge-hex-overflow", "http://0x100000000/wiki/concept/x"},
		{"huge-hex-overflow-many-digits", "http://0xffffffffffffffffffff/wiki/concept/x"},
		{"huge-decimal-overflow", "http://4294967296/wiki/concept/x"},
		{"percent-encoded-ipv6-brackets", "http://%5B::1%5D/wiki/concept/x"},
		{"percent-encoded-ipv6-colons", "http://%3A%3A1/wiki/concept/x"},
		{"percent-inside-ipv6-literal", "http://[%3A%3A1]/wiki/concept/x"},
		{"unclosed-ipv6-literal", "http://[::1%5D/wiki/concept/x"},
	} {
		t.Run(test.name, func(t *testing.T) {
			origin, err := wikiCanonicalOrigin(test.raw)
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.Empty(t, origin)
			require.NotContains(t, err.Error(), test.raw)
		})
	}
}

func TestWikiInteractiveOriginLongBareURLPropagatesTypedError(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	longTail := strings.Repeat("a", 5000)
	for _, test := range []struct {
		name  string
		input string
	}{
		{"long-port-overflow-slash", "https://app.example:99999/" + longTail},
		{"long-port-overflow-backslash", "https://app.example:99999\\" + longTail},
	} {
		t.Run(test.name, func(t *testing.T) {
			links, err := wikiInteractiveURLLinks(ctx, test.input, "kb")
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.Nil(t, links)
			projected, err := ProjectWikiPageEndpointsInContext(ctx,
				&types.WikiPage{KnowledgeBaseID: "kb", Content: test.input}, nil)
			require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
			require.Nil(t, projected)
		})
	}
	validExternal := "https://other.example\\" + longTail
	links, err := wikiInteractiveURLLinks(ctx, validExternal, "kb")
	require.NoError(t, err)
	require.Empty(t, links)
}

func TestWikiInteractiveOriginCancellationPrecedence(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	sink := &wikiOriginErrorSink{err: ErrWikiInteractiveOrigin}
	require.ErrorIs(t, wikiOriginScanError(canceled, sink, nil), context.Canceled)
	require.ErrorIs(t, wikiOriginScanError(context.Background(), sink, nil), ErrWikiInteractiveOrigin)
	require.NoError(t, wikiOriginScanError(context.Background(), nil, nil))
}

func TestWikiInteractiveOriginConfiguredErrorAndExternalMalformedPath(t *testing.T) {
	bad := WithWikiInteractiveRead(context.Background(), "https://%zz.example")
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: "ordinary text"}
	_, err := ProjectWikiPageEndpointsInContext(bad, page, nil)
	require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
	_, err = WikiInteractiveEndpointSlugsWithContext(bad, []*types.WikiPage{page})
	require.ErrorIs(t, err, ErrWikiInteractiveOrigin)

	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	// A malformed escape on a valid external origin must not trigger broad
	// redaction of unrelated external links.
	external := "[EXTERNAL](https://other.example/wiki/concept/private-a%zz)"
	projected, err := ProjectWikiPageEndpointsInContext(ctx, &types.WikiPage{KnowledgeBaseID: "kb", Content: external}, nil)
	require.NoError(t, err)
	require.Equal(t, external, projected.Content)
	// The frozen marked fixture expects a malformed path escape on the
	// configured own origin to be conservatively redacted, not an error.
	own := "https://app.example/wiki/concept/%zz"
	projected, err = ProjectWikiPageEndpointsInContext(ctx, &types.WikiPage{KnowledgeBaseID: "kb", Content: own}, nil)
	require.NoError(t, err)
	require.Empty(t, projected.Content)
}

type wikiOriginRendererFixture struct {
	Name   string   `json:"name"`
	Input  string   `json:"input"`
	Hrefs  []string `json:"hrefs"`
	Origin string   `json:"origin"`
	Own    bool     `json:"own"`
	Error  bool     `json:"error"`
}

func TestWikiInteractiveOriginRendererFixtures(t *testing.T) {
	var fixture struct {
		Scope string                      `json:"scope"`
		Cases []wikiOriginRendererFixture `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(wikiOriginRendererCases, &fixture))
	require.NotEmpty(t, fixture.Cases)
	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			require.NotEmpty(t, test.Hrefs)
			ctx := WithWikiInteractiveRead(context.Background(), test.Origin)
			page := &types.WikiPage{KnowledgeBaseID: "kb", Content: test.Input}
			projected, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
			if test.Error {
				require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
				require.Nil(t, projected)
				_, err = WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
				require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
				return
			}
			require.NoError(t, err)
			if test.Own {
				require.NotContains(t, projected.Content, "PRIVATE")
				require.NotContains(t, projected.Content, "LABEL")
				require.NotContains(t, projected.Content, "private-a")
			} else {
				require.Equal(t, test.Input, projected.Content,
					"valid unrelated external link form remains byte-identical")
			}
		})
	}
}

type wikiOriginReviewCase struct {
	Index  int    `json:"index"`
	Base   string `json:"base"`
	Href   string `json:"href"`
	Valid  bool   `json:"valid"`
	Same   bool   `json:"same"`
	Origin string `json:"origin"`
	Source string `json:"source"`
}

func TestWikiInteractiveOriginReviewFixtureDifferential(t *testing.T) {
	var cases []wikiOriginReviewCase
	require.NoError(t, json.Unmarshal(wikiInteractiveOriginReviewCases, &cases))
	require.NotEmpty(t, cases)
	for _, test := range cases {
		t.Run(strings.Join([]string{test.Base, test.Href}, " "), func(t *testing.T) {
			require.NotEmpty(t, test.Source)
			base, err := wikiCanonicalOrigin(test.Base)
			require.NoError(t, err)
			var actual string
			var actualErr error
			if strings.HasPrefix(test.Href, "//") {
				colon := strings.IndexByte(base, ':')
				require.Greater(t, colon, 0)
				actual, actualErr = wikiCanonicalOriginWithScheme(test.Href, base[:colon])
			} else {
				actual, actualErr = wikiCanonicalOrigin(test.Href)
			}
			if !test.Valid {
				require.ErrorIs(t, actualErr, ErrWikiInteractiveOrigin)
				require.Empty(t, actual)
				require.NotContains(t, actualErr.Error(), test.Href)
				return
			}
			require.NoError(t, actualErr)
			require.Equal(t, test.Origin, actual)
			require.Equal(t, test.Same, base == actual)
		})
	}
}

type wikiOriginReviewRendererCase struct {
	Name      string   `json:"name"`
	Input     string   `json:"input"`
	Hrefs     []string `json:"hrefs"`
	Origin    string   `json:"origin"`
	Own       bool     `json:"own"`
	Error     bool     `json:"error"`
	Preserve  bool     `json:"preserve"`
	AllowSlug string   `json:"allow_slug"`
	Source    string   `json:"source"`
}

func TestWikiInteractiveOriginReviewRendererFixtures(t *testing.T) {
	var fixture struct {
		Scope   string                         `json:"scope"`
		Sources map[string]string              `json:"sources"`
		Cases   []wikiOriginReviewRendererCase `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(wikiOriginReviewRendererCases, &fixture))
	require.NotEmpty(t, fixture.Sources)
	require.NotEmpty(t, fixture.Cases)
	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			require.NotEmpty(t, test.Source)
			require.True(t, len(test.Hrefs) > 0 || test.Error || test.Preserve,
				"every rendered form must attest anchors or explicit non-anchor behavior")
			ctx := WithWikiInteractiveRead(context.Background(), test.Origin)
			page := &types.WikiPage{KnowledgeBaseID: "kb", Content: test.Input}
			visible := map[string]*types.WikiPage(nil)
			if test.AllowSlug != "" {
				visible = map[string]*types.WikiPage{
					test.AllowSlug: {KnowledgeBaseID: "kb", Slug: test.AllowSlug},
				}
			}
			projected, err := ProjectWikiPageEndpointsInContext(ctx, page, visible)
			if test.Error {
				require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
				require.Nil(t, projected)
				_, err = WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
				require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
				return
			}
			require.NoError(t, err)
			if test.Preserve {
				require.Equal(t, test.Input, projected.Content)
			}
			if test.AllowSlug != "" {
				slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
				require.NoError(t, err)
				require.Contains(t, slugs, test.AllowSlug)
			}
			if test.Own {
				require.NotContains(t, projected.Content, "PRIVATE")
				require.NotContains(t, projected.Content, "LABEL")
				require.NotContains(t, projected.Content, "private-a")
			}
		})
	}
}

func TestWikiInteractiveOriginIPv6MappedDistinctAndTrailingDot(t *testing.T) {
	ipv6, err := wikiCanonicalOrigin("http://[::FFFF:127.0.0.1]/x")
	require.NoError(t, err)
	require.Equal(t, "http://[::ffff:7f00:1]", ipv6)
	ipv4, err := wikiCanonicalOrigin("http://127.0.0.1/x")
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1", ipv4)
	require.NotEqual(t, ipv4, ipv6)
	withDot, err := wikiCanonicalOrigin("https://example.com./x")
	require.NoError(t, err)
	withoutDot, err := wikiCanonicalOrigin("https://example.com/x")
	require.NoError(t, err)
	require.Equal(t, "https://example.com.", withDot)
	require.NotEqual(t, withoutDot, withDot)
	userinfo, err := wikiCanonicalOrigin("https://user:synthetic@example.com/x")
	require.NoError(t, err)
	require.Equal(t, "https://example.com", userinfo)
}
