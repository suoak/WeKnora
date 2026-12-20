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

//go:embed testdata/wiki_marked_17_0_5.json
var wikiMarkedParityFixtures []byte

func TestWikiInteractivePinnedMarkedProjectionFixtures(t *testing.T) {
	var cases []struct {
		Name, Input, Expected string
		Hrefs                 []string
	}
	require.NoError(t, json.Unmarshal(wikiMarkedParityFixtures, &cases))
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	for _, test := range cases {
		t.Run(test.Name, func(t *testing.T) {
			page := &types.WikiPage{ID: "own", KnowledgeBaseID: "kb", Slug: "concept/own", Content: test.Input}
			before := wikiDigest(page)
			copy, err := ProjectWikiPageEndpointsInContext(ctx, page, map[string]*types.WikiPage{
				"concept/healthy-b": {KnowledgeBaseID: "kb", Slug: "concept/healthy-b"},
			})
			require.NoError(t, err)
			require.Equal(t, test.Expected, copy.Content)
			require.Equal(t, before, wikiDigest(page), "presentation never changes the signed/stored object")
		})
	}
}

type wikiDelayedCancel struct {
	context.Context
	calls int
}

func (c *wikiDelayedCancel) Err() error {
	c.calls++
	if c.calls >= 500 {
		return context.Canceled
	}
	return nil
}

func TestWikiInteractiveGFMBoundsAndCancellationDiscardPartial(t *testing.T) {
	ctx := WithWikiInteractiveRead(context.Background(), "https://app.example")
	_, err := wikiInteractiveURLLinks(ctx, strings.Repeat("<", 4097), "kb")
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	_, err = wikiInteractiveURLLinks(ctx, "https://app.example/wiki/concept/"+strings.Repeat("a", 4097), "kb")
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	_, err = wikiInteractiveURLLinks(ctx, strings.Repeat("x", (8<<20)+1), "kb")
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	external := "https://other.example/" + strings.Repeat("a", 8192)
	page := &types.WikiPage{KnowledgeBaseID: "kb", Content: external}
	result, err := ProjectWikiPageEndpointsInContext(ctx, page, nil)
	require.NoError(t, err)
	require.Equal(t, external, result.Content)
	cancelled := &wikiDelayedCancel{Context: ctx}
	links, err := wikiInteractiveURLLinks(cancelled, strings.Repeat("plain ", 2048), "kb")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, links, "no partial link proof survives cancellation")
}
