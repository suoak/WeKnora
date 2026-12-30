package access

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProofDiagnosticsClassifyErrorDistinguishesRootCauses(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want proofErrorKind
	}{
		{name: "nil", err: nil, want: kindNone},
		{name: "deadline", err: context.DeadlineExceeded, want: kindDeadline},
		{name: "cancel", err: context.Canceled, want: kindCancel},
		{name: "forbidden", err: ErrForbidden, want: kindForbidden},
		{name: "not_found", err: ErrNotFound, want: kindNotFound},
		{name: "wrapped_deadline", err: fmt.Errorf("outer: %w", context.DeadlineExceeded), want: kindDeadline},
		{name: "wrapped_forbidden", err: fmt.Errorf("outer: %w", ErrForbidden), want: kindForbidden},
		{name: "joined_deadline_forbidden", err: errors.Join(context.DeadlineExceeded, ErrForbidden),
			want: kindDeadline}, // DeadlineExceeded appears first in errors.Is
		{name: "other", err: errors.New("some db error"), want: kindOther},
		{name: "opaque_wrapped_other", err: opaqueWebAccessError(errors.New("internal")), want: kindForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyProofError(tc.err)
			require.Equal(t, tc.want, got, "classifyProofError(%v) = %q, want %q", tc.err, got, tc.want)
		})
	}
}

func TestProofDiagnosticsClassifyCtxErrEmptyOnLiveContext(t *testing.T) {
	require.Equal(t, kindNone, classifyCtxErr(context.Background()))
	require.Equal(t, kindNone, classifyCtxErr(context.TODO()))
	require.Equal(t, kindNone, classifyCtxErr(nil))
}

func TestProofDiagnosticsClassifyCtxErrRecognizesDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1)
	cancel()
	// After cancel before deadline: ctx.Err() returns Canceled, not DeadlineExceeded.
	require.Equal(t, kindCancel, classifyCtxErr(ctx))
}

func TestProofDiagnosticsClassifyCtxErrPastDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	<-ctx.Done() // wait for the deadline to fire
	require.Equal(t, kindDeadline, classifyCtxErr(ctx))
}

func TestProofDiagnosticsRecordStepTracksOrder(t *testing.T) {
	var diag proofDiagnostics
	// Steps that ran before the first failure.
	diag.recordStep(stepResolve)
	diag.recordStep(stepWorkspaceCtx)
	diag.recordStep(stepLoadKBs)
	require.Len(t, diag.sawSteps, 3)
	require.Equal(t, stepResolve, diag.sawSteps[0])
	require.Equal(t, stepWorkspaceCtx, diag.sawSteps[1])
	require.Equal(t, stepLoadKBs, diag.sawSteps[2])
}

func TestProofDiagnosticsRecordStepStopsAfterFirstFailure(t *testing.T) {
	var diag proofDiagnostics
	diag.recordStep(stepResolve)
	// Simulate failure: recordProofFailure sets firstStep.
	recordProofFailure(stepWorkspaceCtx, &diag, context.DeadlineExceeded, nil)
	require.Equal(t, stepWorkspaceCtx, diag.firstStep)
	require.Equal(t, kindDeadline, diag.firstKind)

	// Subsequent steps must not be recorded.
	diag.recordStep(stepLoadKBs)
	require.Len(t, diag.sawSteps, 1) // only stepResolve, not stepLoadKBs
	require.Equal(t, stepResolve, diag.sawSteps[0])
}

func TestProofDiagnosticsOnlyRecordsFirstFailure(t *testing.T) {
	var diag proofDiagnostics
	recordProofFailure(stepResolve, &diag, ErrForbidden, nil)
	require.Equal(t, stepResolve, diag.firstStep)
	require.Equal(t, kindForbidden, diag.firstKind)

	// Second failure at a later step is ignored.
	recordProofFailure(stepLoadKBs, &diag, context.DeadlineExceeded, nil)
	require.Equal(t, stepResolve, diag.firstStep, "first failure must not be overwritten")
	require.Equal(t, kindForbidden, diag.firstKind)
}

func TestProofDiagnosticsNilPointerIsSafe(t *testing.T) {
	// nil diagnostics must not panic.
	var diag *proofDiagnostics
	diag.recordStep(stepResolve)
	recordProofFailure(stepResolve, diag, ErrForbidden, nil)
	// Test passes if no panic.
}

func TestProofDiagnosticsCtxErrDistinctFromRawErr(t *testing.T) {
	// A live ctx with a raw ErrForbidden: ctx.Err() returns nil.
	// The diagnostic must record the real rejection as the first kind,
	// not falsely attribute it to a deadline on a healthy context.
	liveCtx := context.Background()
	var diag proofDiagnostics
	recordProofFailure(stepCheckRefs, &diag, ErrForbidden, liveCtx)
	require.Equal(t, kindForbidden, diag.firstKind)
	require.Equal(t, kindNone, diag.ctxErr, "healthy ctx must not report deadline")
}

func TestProofDiagnosticsRawDeadlineWithHealthyCtx(t *testing.T) {
	// A DB/transport may return a deadline-wrapped error while ctx is still
	// alive (e.g. a DB query deadline shorter than the caller's).
	liveCtx := context.Background()
	var diag proofDiagnostics
	rawDeadline := fmt.Errorf("db query: %w", context.DeadlineExceeded)
	recordProofFailure(stepLoadKBs, &diag, rawDeadline, liveCtx)
	require.Equal(t, kindDeadline, diag.firstKind)
	require.Equal(t, kindNone, diag.ctxErr)
}

func TestProofDiagnosticsBothRawAndCtxDeadline(t *testing.T) {
	// The ctx expired AND the raw error is DeadlineExceeded.
	// Both signals agree: this is a real deadline at the call site.
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	<-ctx.Done()
	var diag proofDiagnostics
	recordProofFailure(stepScopeContext, &diag, context.DeadlineExceeded, ctx)
	require.Equal(t, kindDeadline, diag.firstKind)
	require.Equal(t, kindDeadline, diag.ctxErr)
}

func TestProofDiagnosticsCtxDeadlineWithOpaqueError(t *testing.T) {
	// The ctx expired but the raw error already went through opaqueWebAccessError
	// and is now ErrForbidden. The diagnostic records both: the raw kind
	// (forbidden) is what the caller sees; the ctx kind (deadline) reveals
	// that the ctx itself had expired.
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	<-ctx.Done()
	var diag proofDiagnostics
	recordProofFailure(stepValidateOutput, &diag, ErrForbidden, ctx)
	require.Equal(t, kindForbidden, diag.firstKind)
	require.Equal(t, kindDeadline, diag.ctxErr)
}

func TestProofDiagnosticsNoIdentifiersInKindStrings(t *testing.T) {
	// Every proofErrorKind string must be a fixed enum value.
	// No identifiers, UUIDs, KB IDs, or document IDs appear.
	allKinds := []proofErrorKind{
		kindNone, kindDeadline, kindCancel, kindForbidden, kindNotFound,
		kindMissingRow, kindMismatch, kindScopeViol, kindShapeErr, kindOther,
	}
	for _, k := range allKinds {
		require.Contains(t, []string{
			"none", "deadline", "cancel", "forbidden", "not_found",
			"missing_row", "mismatch", "scope_viol", "shape_err", "other",
		}, string(k), "kind %q is not a known fixed enum", k)
	}
}

func TestProofDiagnosticsNoIdentifiersInStepStrings(t *testing.T) {
	allSteps := []proofStep{
		stepResolve, stepWorkspaceCtx, stepLoadKBs, stepNewScope,
		stepCheckRefs, stepEvidenceMeta, stepValidateOutput, stepScopeContext,
	}
	for _, s := range allSteps {
		require.Contains(t, []string{
			"resolve", "workspace_ctx", "load_kbs", "new_scope",
			"check_refs", "evidence_meta", "validate_output", "scope_context",
		}, string(s), "step %q is not a known fixed enum", s)
	}
}

func TestProofDiagnosticsReturnsForbiddenWhenOriginalErrorIsForbidden(t *testing.T) {
	// Regession: opaqueWebAccessError must still return ErrForbidden for unknown errors.
	// The diagnostic must not change the return value.
	require.Equal(t, ErrForbidden, opaqueWebAccessError(errors.New("unknown transport error")))
	require.Equal(t, ErrForbidden, opaqueWebAccessError(ErrForbidden))
	require.Equal(t, ErrUnauthorized, opaqueWebAccessError(ErrUnauthorized))
	require.Equal(t, ErrNotFound, opaqueWebAccessError(ErrNotFound))
	require.Nil(t, opaqueWebAccessError(nil))
}
