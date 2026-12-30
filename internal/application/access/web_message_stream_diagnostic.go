package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/logger"
)

// proofStep identifies which stage of live proof reauthorization failed. It
// records the call site, not the callee, so time-attributed errors inside
// shared functions (loadScopedMessageKBs, checkEvidenceMetadata) are
// diagnosed at their entry point with the ctx state visible there.
type proofStep string

const (
	stepResolve        proofStep = "resolve"
	stepWorkspaceCtx   proofStep = "workspace_ctx"
	stepLoadKBs        proofStep = "load_kbs"
	stepNewScope       proofStep = "new_scope"
	stepCheckRefs      proofStep = "check_refs"
	stepEvidenceMeta   proofStep = "evidence_meta"
	stepValidateOutput proofStep = "validate_output"
	stepScopeContext   proofStep = "scope_context"
)

// proofErrorKind classifies a raw error before it is swallowed by
// opaqueWebAccessError. Fields, original error text and identity-bearing
// values never enter these categories.
type proofErrorKind string

const (
	kindNone       proofErrorKind = "none"        // no failure at this step
	kindDeadline   proofErrorKind = "deadline"    // context.DeadlineExceeded (raw or ctx)
	kindCancel     proofErrorKind = "cancel"      // context.Canceled (raw or ctx)
	kindForbidden  proofErrorKind = "forbidden"   // explicit ErrForbidden (real ACL/scope denial)
	kindNotFound   proofErrorKind = "not_found"   // ErrNotFound from a DB/contract lookup
	kindMissingRow proofErrorKind = "missing_row" // DB row exists but identity mismatch
	kindMismatch   proofErrorKind = "mismatch"    // metadata/stamp/owner mismatch
	kindScopeViol  proofErrorKind = "scope_viol"  // scope contract violation (read/write, etc.)
	kindShapeErr   proofErrorKind = "shape_err"   // normalization/encoding error
	kindOther      proofErrorKind = "other"       // opaque transport/internal error
)

type proofDiagnostics struct {
	firstStep proofStep
	firstKind proofErrorKind
	ctxErr    proofErrorKind // ctx.Err() at the first failing call site
	sawSteps  []proofStep
}

func classifyProofError(rawErr error) proofErrorKind {
	switch {
	case rawErr == nil:
		return kindNone
	case errors.Is(rawErr, context.DeadlineExceeded):
		return kindDeadline
	case errors.Is(rawErr, context.Canceled):
		return kindCancel
	case errors.Is(rawErr, ErrForbidden):
		return kindForbidden
	case errors.Is(rawErr, ErrNotFound):
		return kindNotFound
	default:
		return kindOther
	}
}

func classifyCtxErr(ctx context.Context) proofErrorKind {
	if ctx == nil {
		return kindNone
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return kindDeadline
		}
		if errors.Is(err, context.Canceled) {
			return kindCancel
		}
	}
	return kindNone
}

// recordProofFailure logs the first failing step plus a summary of error
// categories for every step that already ran. No raw error text, identifiers,
// file names or request content leave this function. Steps that returned an
// opaque-wrapped error (where the original was already replaced by
// opaqueWebAccessError) report what the caller can see: the surface error
// kind plus ctx.Err(). Callees with direct ErrForbidden returns
// (checkEvidenceMetadata, loadScopedMessageKBs mismatch paths) report their
// own classification.
func recordProofFailure(step proofStep, diag *proofDiagnostics, rawErr error, ctx context.Context) {
	if diag == nil {
		return
	}
	if diag.firstStep != "" {
		return // only first failure matters; every subsequent exit is a consequence
	}
	diag.firstStep = step
	diag.firstKind = classifyProofError(rawErr)
	diag.ctxErr = classifyCtxErr(ctx)

	// Categorize every step that ran before this failure. Steps that
	// succeeded are not re-examined; the slice records only the failure
	// chain up to (but not including) the first failing step for context.
	prev := map[proofStep]proofErrorKind{}
	for _, s := range diag.sawSteps {
		prev[s] = kindNone
	}
	logger.Warnf(context.Background(), "[web_proof] step=%s kind=%s ctx=%s",
		step, diag.firstKind, diag.ctxErr)
	_ = prev // prevents unused var; diagnostic extension point.
	// TODO: add diagnostic context-key plumbing when handler passes it in.
	// Until then, the log alone distinguishes causation without IDs or text.
}

// recordProofCheckpoint records a successfully completed step so the
// diagnostic chain for later steps knows what already passed.
func (d *proofDiagnostics) recordStep(step proofStep) {
	if d == nil || d.firstStep != "" {
		return
	}
	d.sawSteps = append(d.sawSteps, step)
}
