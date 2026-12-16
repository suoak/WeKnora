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
	for _, content := range []string{
		"[PRIVATE](https://example.com:65536/wiki/concept/private-a)",
		"<https://%zz.example/wiki/concept/private-a>",
		"https://4294967296/wiki/concept/private-a",
		"<a href=\"http://[::1%25lo]/wiki/concept/private-a\">PRIVATE</a>",
		"https://app.example/wiki/concept/healthy-b https://%zz.example/wiki/concept/private-a",
	} {
		page := &types.WikiPage{KnowledgeBaseID: "kb", Content: content}
		slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
		require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
		require.Nil(t, slugs)
		projected, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
			"concept/healthy-b": {KnowledgeBaseID: "kb", Slug: "concept/healthy-b"},
		})
		require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
		require.Nil(t, projected)
		has, err := WikiHasInternalLink(ctx, "kb", content)
		require.ErrorIs(t, err, ErrWikiInteractiveOrigin)
		require.False(t, has)
	}
	// Unrelated valid external links remain unchanged, even with app-shaped paths.
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: "[EXTERNAL](https://other.example/wiki/concept/private-a)"}
	projected, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
	require.NoError(t, err)
	require.Equal(t, page.Content, projected.Content)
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
