package repository_test

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Explicit synthetic CURRENT-source generator response, parsed by the actual
// production adapter. Never turn retained row metadata into a fresh assertion.
// The supplied response has no inline citations/opaque metadata; navigation
// still requires independent current-source admission in the repository.
func parsedAssetRepairFixture(t *testing.T, ctx context.Context, page *types.WikiPage, answer string) context.Context {
	t.Helper()
	output, err := repository.ParseWikiAssetReconstructionOutput(ctx, answer)
	require.NoError(t, err)
	supported, title, aliases, summary, body := output.Values()
	require.True(t, supported)
	page.Title, page.Aliases, page.Summary, page.Content = title, aliases, summary, body
	page.ChunkRefs = nil
	page.PageMetadata = nil
	ctx, err = repository.WithParsedWikiAssetReconstruction(ctx, page, output)
	require.NoError(t, err, "matching IDs/old row or an input trace alone is not fresh metadata evidence")
	return ctx
}
