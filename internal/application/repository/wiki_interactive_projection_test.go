package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAssetWikiInteractiveProjectionCopiesOriginalAndChecksScope(t *testing.T) {
	page := &types.WikiPage{
		KnowledgeBaseID: "kb", Slug: "concept/current", Title: "B", Content: "[[concept/a|PRIVATE_A]] [[concept/b]]",
		Summary: "[[concept/a|PRIVATE_A]]", InLinks: types.StringArray{"concept/a", "concept/b"},
		OutLinks: types.StringArray{"concept/a", "concept/b"}, ParentSlug: "concept/a",
		Aliases: types.StringArray{"B alias"}, CategoryPath: types.StringArray{"B"},
		PageMetadata: types.JSON(`{"b":true}`),
	}
	original := wikiDigest(page)
	visible := map[string]*types.WikiPage{
		"concept/a": {KnowledgeBaseID: "foreign", Slug: "concept/a"},
		"concept/b": {KnowledgeBaseID: "kb", Slug: "concept/b", OutLinks: types.StringArray{"concept/current"}},
	}
	projected := ProjectWikiPageEndpoints(page, visible)
	require.Equal(t, types.StringArray{"concept/b"}, projected.InLinks)
	require.Empty(t, projected.ParentSlug)
	require.NotContains(t, projected.Content, "PRIVATE_A")
	require.Contains(t, projected.Content, "[[concept/b]]")
	projected.Aliases[0] = "changed"
	projected.CategoryPath[0] = "changed"
	projected.PageMetadata[0] = ' '
	require.Equal(t, original, wikiDigest(page), "projection never mutates storage/sealing input")
	require.False(t, WikiInteractiveReadActive(context.Background()))
	require.True(t, WikiInteractiveReadActive(WithWikiInteractiveRead(context.Background())))
	ctx := context.WithValue(
		WithWikiInteractiveRead(context.Background()), wikiGenerationProofKey{}, &wikiGenerationProof{Tenant: 1},
	)
	require.False(t, WikiInteractiveReadActive(ctx), "server generation proof overrides presentation intent")
}

func TestAssetWikiLinkDenialDoesNotHideOperationalErrors(t *testing.T) {
	operational := errors.New("dependency failure")
	require.True(t, WikiLinkReadDenied(types.ErrAssetNotVisible))
	require.False(t, WikiLinkReadDenied(errors.Join(types.ErrAssetNotVisible, operational)))
	require.False(t, WikiLinkReadDenied(context.Canceled))
}
