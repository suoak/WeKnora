package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPersonalFailureClassificationsRemainDistinct(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{access.ErrForbidden, "unknown_execution_error"},
		{errors.New("resource denied or unavailable"), "unknown_execution_error"},
		{gorm.ErrRecordNotFound, "metadata_missing"},
		{context.Canceled, "context_canceled"},
		{context.DeadlineExceeded, "request_deadline"},
		{access.ErrOwnershipForbidden, "permission_denied"},
	} {
		ctx, _ := perftrace.New(context.Background())
		result, err := personalFailure(ctx, perftrace.FailureMetadataHydration, tc.err)
		require.NoError(t, err)
		require.True(t, result.IsError)
		require.Equal(t, tc.want, usageError(ctx, result, nil))
	}
	result := mcp.NewToolResultError("resource denied or unavailable")
	require.Equal(t, "unknown_execution_error", usageError(context.Background(), result, nil))
}

type interruptedUsageWriter struct{ header http.Header }

func (w *interruptedUsageWriter) Header() http.Header { return w.header }
func (w *interruptedUsageWriter) WriteHeader(int)     {}
func (w *interruptedUsageWriter) Write(p []byte) (int, error) {
	return len(p) - 1, nil
}

func TestPersonalFailureRecordsShortWriteWithoutRetryingOrChangingResult(t *testing.T) {
	ctx, _ := perftrace.New(context.Background())
	writer := &usageHTTPWriter{
		ResponseWriter: &interruptedUsageWriter{header: http.Header{}}, ctx: ctx,
	}
	n, err := writer.Write([]byte("frame"))
	require.NoError(t, err)
	require.Equal(t, 4, n)
	failure, ok := perftrace.FailureFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, "transport", failure.Stage)
	require.Equal(t, "stream_interrupted", failure.Cause)
}

func TestPersonalFailureBoundaryKeepsPrivateErrorsOpaque(t *testing.T) {
	ctx, trace := perftrace.New(context.Background())
	handler := personalToolBoundary(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("private-object credential-token SQL-password")
	})
	result, err := handler(ctx, mcp.CallToolRequest{})
	require.NoError(t, err)
	require.True(t, result.IsError)
	text := result.Content[0].(mcp.TextContent).Text
	require.NotContains(t, text, "private-object")
	require.NotContains(t, text, "credential-token")
	require.NotContains(t, text, "SQL-password")
	require.Contains(t, text, "does not establish")
	require.Equal(t, "unknown_execution_error", usageError(ctx, result, nil))
	require.NotNil(t, trace.Summary()["failure"])
}

func TestPersonalFailureBoundaryRecordsPanicWithoutPayload(t *testing.T) {
	ctx, _ := perftrace.New(context.Background())
	handler := personalToolBoundary(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("private-object credential-token")
	})
	result, err := handler(ctx, mcp.CallToolRequest{})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.False(t, strings.Contains(result.Content[0].(mcp.TextContent).Text, "credential-token"))
	require.Equal(t, "internal_panic", usageError(ctx, result, nil))
}

func TestPersonalScopeFailureRecordsBoundedCauseWithoutPayload(t *testing.T) {
	var output bytes.Buffer
	previous := logger.GetLogger(context.Background()).Logger.Out
	logger.SetOutput(&output)
	defer logger.SetOutput(previous)

	for _, tc := range []struct {
		err  error
		want string
	}{
		{access.ErrPortalKBAmbiguous, "invalid_arguments"},
		{types.ErrDocumentSnapshotBudgetExceeded, "execution_budget_exhausted"},
		{types.ErrLegacySourceRestricted, "source_proof_failed"},
		{fmt.Errorf("opaque: %w", context.DeadlineExceeded), "request_deadline"},
		{fmt.Errorf("opaque: %w", access.ErrUnauthorized), "permission_denied"},
		{fmt.Errorf("opaque: %w", access.ErrForbidden), "unknown_execution_error"},
		{errors.New("private-object credential-token SQL-password"), "unknown_execution_error"},
	} {
		ctx, trace := perftrace.New(context.Background())
		recordPersonalScopeFailure(ctx, tc.err)
		detail, ok := perftrace.FailureFromContext(ctx)
		require.True(t, ok)
		require.Equal(t, "scope_resolution", detail.Stage)
		require.Equal(t, tc.want, detail.Cause)
		encoded, err := json.Marshal(trace.Summary())
		require.NoError(t, err)
		for _, secret := range []string{"credential-token", "SQL-password", "private-object"} {
			require.NotContains(t, string(encoded), secret)
			require.NotContains(t, output.String(), secret)
		}
	}
	require.Contains(t, output.String(), "scope_resolution_failed")
	require.Contains(t, output.String(), "cause=request_deadline")

	// A request without a trace still keeps its client-facing response intact.
	out := httptest.NewRecorder()
	writePersonalScopeError(out, httptest.NewRequest("POST", personalPath, nil), context.DeadlineExceeded)
	require.Equal(t, http.StatusGatewayTimeout, out.Code)
	require.Equal(t, "scope_timeout", out.Header().Get("X-KnowHub-Error-Code"))
}
