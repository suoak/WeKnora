package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiFreshMetadataParsedOutputAloneGrantsNothing(t *testing.T) {
	ctx := context.Background()
	output, err := ParseWikiAssetReconstructionOutput(ctx,
		`{"supported":true,"title":"Current B","aliases":["B"],"summary":"Current B","markdown":"Only B"}`)
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "page", TenantID: 1, KnowledgeBaseID: "kb", PageType: "concept",
		Title: "Current B", Aliases: types.StringArray{"B"}, Summary: "Current B", Content: "Only B",
	}
	_, err = WithParsedWikiAssetReconstruction(ctx, page, output)
	require.ErrorIs(t, err, ErrWikiMCPUnverified, "parsed model JSON cannot replace private generation/input trace")
	_, err = WithParsedWikiAssetReconstruction(ctx, page, WikiAssetReconstructionOutput{})
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	_, _, aliases, _, _ := output.Values()
	aliases[0] = "RETAINED_A"
	_, _, actual, _, _ := output.Values()
	require.Equal(t, types.StringArray{"B"}, actual, "callers cannot mutate the opaque parsed output")
	unsupported, err := ParseWikiAssetReconstructionOutput(ctx,
		`{"supported":false,"title":"","aliases":[],"summary":"","markdown":""}`)
	require.NoError(t, err)
	_, err = WithParsedWikiAssetReconstruction(ctx, page, unsupported)
	require.ErrorIs(t, err, ErrWikiMCPUnverified)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = ParseWikiAssetReconstructionOutput(canceled, `{}`)
	require.ErrorIs(t, err, context.Canceled)
}
