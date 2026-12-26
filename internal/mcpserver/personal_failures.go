package mcpserver

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"gorm.io/gorm"
)

// Opaque service errors stay unknown. In particular ErrForbidden and the old
// generic "resource denied or unavailable" cover more than authorization.
func personalFailure(ctx context.Context, stage perftrace.FailureStage, err error) (*mcp.CallToolResult, error) {
	cause := perftrace.CauseUnknown
	switch {
	case errors.Is(err, types.ErrLegacySourceRestricted), errors.Is(err, types.ErrExactDocumentScope):
		cause = perftrace.CauseSourceProof
	case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, sql.ErrNoRows), errors.Is(err, access.ErrNotFound):
		cause = perftrace.CauseMetadataMissing
	case errors.Is(err, access.ErrUnauthorized), errors.Is(err, access.ErrOwnershipForbidden):
		cause = perftrace.CausePermissionDenied
	}
	perftrace.RecordFailure(ctx, stage, perftrace.WithFailure(stage, cause, err))
	return mcp.NewToolResultError(safePersonalFailureText(ctx)), nil
}

// personalScopeFailureCause maps scope-resolution errors to a fixed vocabulary.
// The error text is never copied: it may carry database or resource details.
func personalScopeFailureCause(err error) perftrace.FailureCause {
	switch {
	case err == nil:
		return perftrace.CauseUnknown
	case errors.Is(err, context.DeadlineExceeded):
		return perftrace.CauseDeadline
	case errors.Is(err, context.Canceled):
		return perftrace.CauseCanceled
	case errors.Is(err, access.ErrPortalKBAmbiguous):
		return perftrace.CauseInvalidArguments
	case errors.Is(err, types.ErrDocumentSnapshotBudgetExceeded):
		return perftrace.CauseBudgetExhausted
	case errors.Is(err, types.ErrLegacySourceRestricted), errors.Is(err, types.ErrExactDocumentScope):
		return perftrace.CauseSourceProof
	case errors.Is(err, types.ErrPrivateKnowledgeBase):
		return perftrace.CauseCandidateRejected
	case errors.Is(err, gorm.ErrRecordNotFound), errors.Is(err, sql.ErrNoRows), errors.Is(err, access.ErrNotFound):
		return perftrace.CauseMetadataMissing
	case errors.Is(err, access.ErrUnauthorized), errors.Is(err, access.ErrOwnershipForbidden):
		return perftrace.CausePermissionDenied
	default:
		return perftrace.CauseUnknown
	}
}

// recordPersonalScopeFailure annotates a terminal HTTP admission failure with
// fixed perftrace labels and emits one anonymous server-side diagnostic line.
// It never records a Key, user, KB name or request payload, and it does not
// change the client response.
func recordPersonalScopeFailure(ctx context.Context, err error) {
	if err == nil {
		return
	}
	cause := personalScopeFailureCause(err)
	if cause == perftrace.CauseUnknown && ctx != nil && ctx.Err() != nil {
		cause = personalScopeFailureCause(ctx.Err())
	}
	perftrace.RecordFailure(ctx, perftrace.FailureScopeResolution,
		perftrace.WithFailure(perftrace.FailureScopeResolution, cause, err))
	detail, ok := perftrace.FailureFromContext(ctx)
	if !ok {
		return
	}
	logger.Warnf(context.Background(),
		"[PersonalMCPPerf] scope_resolution_failed stage=%s cause=%s sql_state=%s request=%s",
		detail.Stage, detail.Cause, detail.SQLState, perftrace.IDFromContext(ctx))
}

func safePersonalFailureText(ctx context.Context) string {
	const prefix = "resource denied or unavailable. "
	if failure, ok := perftrace.FailureFromContext(ctx); ok {
		switch failure.Cause {
		case "request_deadline", "execution_budget_exhausted":
			return prefix + "The tool time budget ended; no verified result was returned."
		case "context_canceled", "stream_interrupted":
			return prefix + "The tool call was interrupted; no verified result was returned."
		case "source_proof_failed":
			return prefix + "Source verification could not be completed."
		case "database_query_failed", "dependency_unavailable", "connection_wait":
			return prefix + "A tool dependency could not complete the request."
		case "permission_denied", "key_invalid", "user_inactive":
			return prefix + "Current authorization did not permit this operation."
		}
	}
	return prefix + "The tool could not complete; this does not establish that the knowledge is absent."
}
