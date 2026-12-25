package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestPersonalWikiProofDiagnosticsOpaque(t *testing.T) {
	const opaque = "resource denied or unavailable. The tool could not complete; " +
		"this does not establish that the knowledge is absent."
	for _, reason := range []string{
		"candidate_unavailable", "missing_provenance", "invalid_provenance", "page_validation_failed",
		"unauthorized_source", "source_version_changed", "asset_unavailable",
	} {
		t.Run(reason, func(t *testing.T) {
			ctx, _ := perftrace.New(context.Background())
			ctx = logger.WithPrivatePayload(ctx)
			ctx, d := repository.WithWikiReadDiagnostics(ctx)
			repository.RecordWikiReadFailure(ctx, "seal", reason)
			result, err := personalFailure(ctx, perftrace.FailureMetadataHydration, access.ErrForbidden)
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Equal(t, opaque, result.Content[0].(mcp.TextContent).Text)
			require.Equal(t, "unknown_execution_error", usageError(ctx, result, nil))
			require.Empty(t, d.Reasons())
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			require.NotContains(t, string(raw), reason)
			require.NotContains(t, string(raw), "InternalFailures")
		})
	}
}
