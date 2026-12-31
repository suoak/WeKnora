package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/logger"
)

type proofStep string

const (
	stepMessage        proofStep = "message"
	stepCaller         proofStep = "caller"
	stepDependencies   proofStep = "dependencies"
	stepNormalize      proofStep = "normalize"
	stepPolicy         proofStep = "policy"
	stepResolve        proofStep = "resolve"
	stepWorkspaceMode  proofStep = "workspace_mode"
	stepWorkspaceCtx   proofStep = "workspace_ctx"
	stepEvidence       proofStep = "evidence"
	stepLoadDocument   proofStep = "load_document"
	stepLoadKBFilter   proofStep = "load_kb_filter"
	stepLoadKB         proofStep = "load_kb"
	stepNewScope       proofStep = "new_scope"
	stepCheckRefs      proofStep = "check_refs"
	stepEvidenceMeta   proofStep = "evidence_meta"
	stepCitedRefs      proofStep = "cited_refs"
	stepValidateOutput proofStep = "validate_output"
	stepScopeContext   proofStep = "scope_context"
)

type proofDetail string

const (
	detailNone             proofDetail = "none"
	detailInvalidShape     proofDetail = "invalid_shape"
	detailMissingRow       proofDetail = "missing_row"
	detailIdentityMismatch proofDetail = "identity_mismatch"
	detailEvidenceMismatch proofDetail = "evidence_mismatch"
)

// proofDiagnostics opts stream authorization into diagnostics at terminal
// failure sites. Each site reports once, before wrappers normalize its error.
// Successful steps have no diagnostic work.
type proofDiagnostics struct {
	enabled           bool
	notFound          func(error) bool
	preserveReadCause bool
}

func (d proofDiagnostics) failure(ctx context.Context, step proofStep, detail proofDetail, cause error) {
	if !d.enabled {
		return
	}
	// Sample context state separately from the error returned by the operation.
	ctxState := "none"
	if ctx != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			ctxState = "deadline"
		case context.Canceled:
			ctxState = "canceled"
		}
	}
	notFound := errors.Is(cause, ErrNotFound)
	if d.notFound != nil {
		notFound = d.notFound(cause) || notFound
	}
	// Only fixed fields go to the application logger, without a request entry.
	logger.Warnf(context.Background(),
		"[web_proof] step=%s detail=%s forbidden=%t unauthorized=%t deadline=%t canceled=%t not_found=%t ctx=%s",
		step, detail, errors.Is(cause, ErrForbidden), errors.Is(cause, ErrUnauthorized),
		errors.Is(cause, context.DeadlineExceeded), errors.Is(cause, context.Canceled),
		notFound, ctxState)
}

func (d proofDiagnostics) lookupFailure(ctx context.Context, step proofStep, cause error, missing bool) {
	if !d.enabled {
		return
	}
	if cause != nil {
		d.failure(ctx, step, detailNone, cause)
		return
	}
	if missing {
		d.failure(ctx, step, detailMissingRow, ErrForbidden)
		return
	}
	d.failure(ctx, step, detailIdentityMismatch, ErrForbidden)
}
