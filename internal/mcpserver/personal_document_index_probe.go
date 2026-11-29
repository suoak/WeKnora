//go:build portal_document_index_probe

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/mark3labs/mcp-go/mcp"
)

type documentIndexProbeKey struct{}

// WithDocumentIndexProbe is an operator-owned context marker, never a request
// argument, HTTP header or authorization capability. Production excludes it.
func WithDocumentIndexProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, documentIndexProbeKey{}, true)
}

func portalDocumentIndexProbeRequested(ctx context.Context) bool {
	enabled, _ := ctx.Value(documentIndexProbeKey{}).(bool)
	return enabled
}

// Requires exact reviewed Go overlay, so the experiment cannot silently build
// while its MCP branch or payload ceiling is absent.
func DocumentIndexProbeCompiledBase() string { return portalDocumentIndexProbeOverlayBase() }

func (s *PersonalServer) personalDocumentIndexProbe(
	ctx context.Context,
	r mcp.CallToolRequest,
) (*mcp.CallToolResult, error) {
	result, err := s.knowledge.ReadDocumentIndexedQuery(ctx, r.GetString("knowledge_id", ""),
		r.GetString("query", ""), r.GetInt("offset", 0), r.GetInt("limit", 20))
	if err != nil {
		return personalFailure(ctx, perftrace.FailureDocumentRead, err)
	}
	tool, err := personalJSON(ctx, result)
	if err != nil {
		return nil, err
	}
	// Check the actual sanitized MCP result, including duplicated structured
	// content. Reserve 4KiB for the controlled RPC envelope (fixed numeric ID).
	wire, err := json.Marshal(tool)
	if err != nil || len(wire) > (1<<20)-4096 {
		return personalFailure(
			ctx,
			perftrace.FailureOutputProjection,
			errors.New("document index probe output budget exceeded"),
		)
	}
	return tool, nil
}
