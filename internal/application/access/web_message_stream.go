package access

import (
	"context"
	"errors"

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
	var diag proofDiagnostics

	if message == nil || message.ExecutionContext.KnowledgeScope == nil {
		return nil, nil, ErrForbidden
	}
	if message.Role != "assistant" {
		return nil, nil, ErrForbidden
	}
	if message.IsCompleted {
		return AuthorizeScopedMessage(ctx, message, deps)
	}

	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 || caller.UserID == "" {
		return nil, nil, ErrUnauthorized
	}
	if deps.Resolver == nil || deps.KnowledgeBases == nil || deps.Documents == nil {
		return nil, nil, ErrForbidden
	}
	normalized, err := message.ExecutionContext.KnowledgeScope.Normalize()
	if err != nil {
		return nil, nil, ErrForbidden
	}
	policy := effectiveWebKnowledgePolicy(deps.Resolver, deps.Policy)
	if policy == nil {
		gate, ok := deps.Documents.(interface{ DocumentACLReadEnabled() bool })
		if ok && gate.DocumentACLReadEnabled() {
			return nil, nil, ErrForbidden
		}
	}
	diag.recordStep(stepResolve)
	ws, err := deps.Resolver.Resolve(ctx, normalized)
	if err != nil {
		recordProofFailure(stepResolve, &diag, err, ctx)
		return nil, nil, opaqueWebAccessError(err)
	}
	if !ws.ReadOnly() {
		return nil, nil, ErrForbidden
	}
	diag.recordStep(stepWorkspaceCtx)
	liveCtx, err := ws.Context(ctx)
	if err != nil {
		recordProofFailure(stepWorkspaceCtx, &diag, err, ctx)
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
		return nil, nil, ErrForbidden
	}

	diag.recordStep(stepLoadKBs)
	kbByID, err := loadScopedMessageKBs(liveCtx, message, normalized, WebMessageFileDeps{
		KnowledgeBases: deps.KnowledgeBases, Documents: deps.Documents,
	})
	if err != nil {
		recordProofFailure(stepLoadKBs, &diag, err, liveCtx)
		return nil, nil, err
	}
	kbs := make([]*types.KnowledgeBase, 0, len(kbByID))
	for _, kb := range kbByID {
		kbs = append(kbs, kb)
	}
	diag.recordStep(stepNewScope)
	scope, err := NewWebKnowledgeReadScope(liveCtx, ws, kbs, deps.KnowledgeBases, policy, deps.Documents)
	if err != nil {
		recordProofFailure(stepNewScope, &diag, err, liveCtx)
		return nil, nil, opaqueWebAccessError(err)
	}
	if len(clean) > 0 {
		diag.recordStep(stepCheckRefs)
		if err := scope.CheckReferences(liveCtx, clean); err != nil {
			recordProofFailure(stepCheckRefs, &diag, err, liveCtx)
			return nil, nil, opaqueWebAccessError(err)
		}
		diag.recordStep(stepEvidenceMeta)
		if err := checkEvidenceMetadata(liveCtx, clean, deps.Documents); err != nil {
			recordProofFailure(stepEvidenceMeta, &diag, err, liveCtx)
			return nil, nil, err
		}
	}
	if err := checkCitedReferencesInEvidence(message.KnowledgeReferences, clean); err != nil {
		return nil, nil, err
	}
	diag.recordStep(stepValidateOutput)
	if err := scope.ValidateOutput(liveCtx); err != nil {
		recordProofFailure(stepValidateOutput, &diag, err, liveCtx)
		return nil, nil, opaqueWebAccessError(err)
	}
	diag.recordStep(stepScopeContext)
	scopedCtx, err := scope.Context(liveCtx)
	if err != nil {
		recordProofFailure(stepScopeContext, &diag, err, liveCtx)
		return nil, nil, opaqueWebAccessError(err)
	}
	return scopedCtx, scope, nil
}
