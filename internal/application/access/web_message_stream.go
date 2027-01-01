package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
)

// ErrScopedStreamEvidencePending means the caller is still live-authorized for
// the stored scope, but a pending scoped stream has no shared server-verified
// source closure yet. Callers must fail closed with an explicit retry instead
// of replaying buffered events as if they were authorized.
var ErrScopedStreamEvidencePending = errors.New("scoped stream evidence pending")

// AuthorizeScopedMessageStream reauthorizes live workspace membership and the
// exact current KB/document read scope for a stored scoped message's stream.
// Completed messages must satisfy the full completed-message proof contract.
// Pending assistant messages are authorized only once a shared server-verified
// pending closure exists and still validates against live permissions; a live
// denial is always returned before any pending-evidence retry signal. The
// stored KnowledgeScope is never treated as permission and there is no Portal,
// org-share or shared-agent fallback.
func AuthorizeScopedMessageStream(
	ctx context.Context, message *types.Message, deps WebScopedMessageDeps,
) (context.Context, *WebKnowledgeReadScope, error) {
	diag := proofDiagnostics{enabled: true, notFound: deps.StreamProofNotFound, preserveReadCause: true}

	if message == nil || message.ExecutionContext.KnowledgeScope == nil {
		diag.failure(ctx, stepMessage, detailInvalidShape, ErrForbidden)
		return nil, nil, ErrForbidden
	}
	if message.Role != "assistant" {
		diag.failure(ctx, stepMessage, detailInvalidShape, ErrForbidden)
		return nil, nil, ErrForbidden
	}
	if message.IsCompleted {
		return authorizeScopedMessageContext(ctx, message, deps, diag)
	}

	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || caller.UserID == "" {
		diag.failure(ctx, stepCaller, detailNone, ErrUnauthorized)
		return nil, nil, ErrUnauthorized
	}
	if deps.Resolver == nil || deps.KnowledgeBases == nil || deps.Documents == nil {
		diag.failure(ctx, stepDependencies, detailNone, ErrForbidden)
		return nil, nil, ErrForbidden
	}
	normalized, err := message.ExecutionContext.KnowledgeScope.Normalize()
	if err != nil {
		diag.failure(ctx, stepNormalize, detailInvalidShape, err)
		return nil, nil, ErrForbidden
	}
	policy := effectiveWebKnowledgePolicy(deps.Resolver, deps.Policy)
	if policy == nil {
		gate, ok := deps.Documents.(interface{ DocumentACLReadEnabled() bool })
		if ok && gate.DocumentACLReadEnabled() {
			diag.failure(ctx, stepPolicy, detailNone, ErrForbidden)
			return nil, nil, ErrForbidden
		}
	}
	ws, err := deps.Resolver.Resolve(ctx, normalized)
	if err != nil {
		diag.failure(ctx, stepResolve, detailNone, err)
		return nil, nil, opaqueWebAccessError(err)
	}
	if !ws.ReadOnly() {
		diag.failure(ctx, stepWorkspaceMode, detailNone, ErrForbidden)
		return nil, nil, ErrForbidden
	}
	liveCtx, err := ws.Context(ctx)
	if err != nil {
		diag.failure(ctx, stepWorkspaceCtx, detailNone, err)
		return nil, nil, opaqueWebAccessError(err)
	}

	// Live workspace/member authorization passed. Only now may an unproven
	// pending stream ask the client to retry.
	execution := message.ExecutionContext
	if !execution.KnowledgeEvidenceVerified {
		return nil, nil, ErrScopedStreamEvidencePending
	}
	clean, err := types.CanonicalKnowledgeEvidence(execution.KnowledgeEvidence)
	if err != nil {
		diag.failure(liveCtx, stepEvidence, detailInvalidShape, err)
		return nil, nil, ErrForbidden
	}

	kbByID, err := loadScopedMessageKBs(liveCtx, message, normalized, WebMessageFileDeps{
		KnowledgeBases: deps.KnowledgeBases, Documents: deps.Documents,
	}, diag)
	if err != nil {
		return nil, nil, err
	}
	kbs := make([]*types.KnowledgeBase, 0, len(kbByID))
	for _, kb := range kbByID {
		kbs = append(kbs, kb)
	}
	scope, err := NewWebKnowledgeReadScope(liveCtx, ws, kbs, deps.KnowledgeBases, policy, deps.Documents)
	if err != nil {
		diag.failure(liveCtx, stepNewScope, detailNone, err)
		return nil, nil, opaqueWebAccessError(err)
	}
	if len(clean) > 0 {
		if err := scope.CheckReferences(liveCtx, clean); err != nil {
			diag.failure(liveCtx, stepCheckRefs, detailNone, err)
			return nil, nil, diag.boundPublicationReadError(liveCtx, err)
		}
		if err := checkEvidenceMetadata(liveCtx, clean, deps.Documents, diag); err != nil {
			return nil, nil, err
		}
	}
	if err := checkCitedReferencesInEvidence(message.KnowledgeReferences, clean); err != nil {
		diag.failure(liveCtx, stepCitedRefs, detailEvidenceMismatch, err)
		return nil, nil, err
	}
	if err := scope.ValidateOutput(liveCtx); err != nil {
		diag.failure(liveCtx, stepValidateOutput, detailNone, err)
		return nil, nil, diag.boundPublicationReadError(liveCtx, err)
	}
	scopedCtx, err := scope.Context(liveCtx)
	if err != nil {
		diag.failure(liveCtx, stepScopeContext, detailNone, err)
		return nil, nil, opaqueWebAccessError(err)
	}
	return scopedCtx, scope, nil
}

// Later proof stages may return an existing driver observation. Preserve it
// internally only after verifying this exact unwritten frame and phase; bare,
// foreign, mixed or refused errors keep the public opaque access contract.
func (d proofDiagnostics) boundPublicationReadError(ctx context.Context, err error) error {
	at, read := StreamReadInterruptionCause(err)
	if read != nil && event.IsOverallPublicationReadDeadline(ctx,
		event.BindOverallPublicationReadDeadline(ctx, read, at)) {
		return d.readError(read)
	}
	return opaqueWebAccessError(err)
}
