package session

import (
	"context"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/application/access"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

func (h *Handler) checkPendingStartup(ctx context.Context, req *qaRequestContext) error {
	lifecycle, ok := h.streamManager.(interfaces.PendingInputLifecycle)
	if !ok || req.pendingLifecycleKey == nil {
		return access.ErrForbidden
	}
	key := *req.pendingLifecycleKey
	state, err := lifecycle.LookupPendingInput(ctx, req.sessionID)
	if err != nil {
		return err
	}
	_, target, run := key.IDs()
	if state == nil || state.Key != key || state.Token != req.pendingLifecycleToken || state.Phase != "prepared" ||
		req.assistantMessage == nil || req.assistantMessage.ID != target || req.requestID != run ||
		req.assistantMessage.RequestID != run || req.assistantMessage.SessionID != key.SessionID {
		return apperrors.NewConflictError("Pending input was stopped or needs review")
	}
	return ctx.Err()
}

func (h *Handler) publishPendingOrLiveRun(ctx context.Context, req *qaRequestContext) error {
	if req.pendingLifecycleKey != nil {
		return h.checkPendingStartup(ctx, req)
	}
	return h.streamManager.SetLiveRun(logger.CloneContext(ctx), req.sessionID, req.assistantMessage.ID, req.requestID)
}

// Optional, read-only admission after the unique Start acknowledgement. This
// does not change stored records or the shared StreamManager interface.
type pendingInputStartupChecker interface {
	ConfirmPendingInputStartup(context.Context, interfaces.PendingInputKey, string) (bool, error)
}

func (h *Handler) issuePendingStartup(ctx context.Context, req *qaRequestContext, qa *types.QARequest) error {
	if req.pendingLifecycleKey == nil {
		return nil
	}
	if err := h.checkPendingStartup(ctx, req); err != nil {
		return err
	}
	// Do not mutate req while the existing UI memo goroutine reads it.
	fresh := *req
	if err := h.refreshSteerKnowledgeScope(ctx, &fresh, nil); err != nil {
		return err
	}
	if !knowledgeScopesEquivalent(req.knowledgeScope, fresh.knowledgeScope) {
		return access.ErrForbidden
	}
	lifecycle := h.streamManager.(interfaces.PendingInputLifecycle)
	won, err := lifecycle.StartPendingInput(ctx, *req.pendingLifecycleKey, req.pendingLifecycleToken)
	if err != nil {
		return err
	} // Lost acknowledgement is not permission to enter QA.
	if !won {
		return apperrors.NewConflictError("Pending input was stopped or needs review")
	}
	checker, ok := h.streamManager.(pendingInputStartupChecker)
	if !ok {
		return apperrors.NewServiceUnavailableError("Pending input startup could not be verified")
	}
	confirmed, err := checker.ConfirmPendingInputStartup(ctx, *req.pendingLifecycleKey, req.pendingLifecycleToken)
	if err != nil {
		return err
	}
	if !confirmed {
		return apperrors.NewConflictError("Pending input was stopped or needs review")
	}
	qa.CustomAgent, qa.KnowledgeScope = fresh.customAgent, fresh.knowledgeScope.Clone()
	qa.KnowledgeScopeAdmitted = fresh.knowledgeScopeAdmitted
	return ctx.Err()
}

// A never-issued draft can be sealed even when its create acknowledgement was
// lost. Exact stable IDs, owner-scoped service checks and the original seal /
// terminal methods are reused; a successful verified row is never touched.
func (h *Handler) sealUnstartedPending(ctx context.Context, req *qaRequestContext) {
	proofs, ok := h.messageService.(interfaces.MessageStreamEvidenceService)
	if !ok || req.pendingLifecycleKey == nil {
		return
	}
	finalizer, ok := h.messageService.(interfaces.MessageFailureTerminalService)
	if !ok {
		return
	}
	key := *req.pendingLifecycleKey
	_, id, run := key.IDs()
	row, err := proofs.GetMessageStreamAuth(ctx, key.SessionID, id)
	if err != nil || row == nil || row.ID != id || row.RequestID != run || row.Role != "assistant" ||
		row.SessionID != key.SessionID || row.IsCompleted && row.ExecutionContext.KnowledgeEvidenceVerified {
		return
	}
	if access.IsScopedMessage(row) {
		if err := proofs.ClearMessageEvidence(ctx, key.SessionID, id); err != nil {
			return
		}
	}
	terminal := &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error",
		Stage: "agent_execution", RequestID: run,
	}
	if req.streamCtx != nil {
		if cause := req.streamCtx.getFailureTerminal(); cause != nil {
			terminal = types.CloneMessageExecutionTerminal(cause)
			terminal.RequestID = run
		} else if req.streamCtx.userStopped.Load() {
			terminal.Code, terminal.StopReason = "cancelled", "parent_cancelled"
		}
	}
	payload, err := json.Marshal(terminal)
	if err != nil {
		return
	}
	_ = finalizer.FinalizeMessageFailure(ctx, key.SessionID, id, run, payload)
}

func (h *Handler) finishPendingExit(ctx context.Context, req *qaRequestContext) bool {
	if req.pendingLifecycleKey == nil {
		return false
	}
	lifecycle, ok := h.streamManager.(interfaces.PendingInputLifecycle)
	if !ok {
		return false
	}
	state, lookupErr := lifecycle.LookupPendingInput(ctx, req.sessionID)
	if lookupErr != nil || state == nil || state.Key != *req.pendingLifecycleKey ||
		state.Token != req.pendingLifecycleToken {
		return false // A later child owns the receipt; an old defer cannot reseal its successful source.
	}
	if state.Phase == "complete" {
		return true // The prior verified completion and owning exit are already committed.
	}
	proofs, ok := h.messageService.(interfaces.MessageStreamEvidenceService)
	if !ok {
		// Invocation exit is known independently of a failed metadata capability.
		_ = lifecycle.FinishPendingInput(ctx, *req.pendingLifecycleKey, req.pendingLifecycleToken, false)
		return false
	}
	key := *req.pendingLifecycleKey
	_, id, run := key.IDs()
	row, err := proofs.GetMessageStreamAuth(ctx, key.SessionID, id)
	success := state.Phase != "stopped" && err == nil && row != nil && row.ID == id &&
		row.RequestID == run && row.SessionID == key.SessionID &&
		row.Role == "assistant" && row.IsCompleted && row.ExecutionContext.ExecutionTerminal == nil &&
		(!access.IsScopedMessage(row) || row.ExecutionContext.KnowledgeEvidenceVerified)
	if req.streamCtx != nil && (req.streamCtx.userStopped.Load() || req.streamCtx.getFailureTerminal() != nil ||
		req.streamCtx.asyncCtx != nil && req.streamCtx.asyncCtx.Err() != nil) {
		success = false
	}
	if !success {
		h.sealUnstartedPending(ctx, req)
	}
	return lifecycle.FinishPendingInput(ctx, key, req.pendingLifecycleToken, success) == nil && success
}

func (h *Handler) finishPendingSource(ctx context.Context, req *qaRequestContext, retain bool) {
	if req.assistantMessage == nil || req.session == nil {
		return
	}
	if retainer, ok := h.streamManager.(interface {
		RetainPendingInputSourceExit(context.Context, interfaces.PendingInputKey) error
	}); ok && retain {
		key := interfaces.PendingInputKey{
			TenantID: req.session.TenantID, OwnerID: req.session.UserID, SessionID: req.sessionID,
			SourceMessage: req.assistantMessage.ID, SourceRun: req.requestID,
		}
		if err := retainer.RetainPendingInputSourceExit(ctx, key); err != nil {
			logger.Warnf(ctx, "retained source exit could not be recorded")
		}
		return
	}
	finisher, ok := h.streamManager.(interface {
		FinishPendingInputSource(context.Context, string, string, string) error
	})
	if !ok || req.assistantMessage == nil {
		return
	}
	if err := finisher.FinishPendingInputSource(
		ctx, req.sessionID, req.assistantMessage.ID, req.requestID); err != nil {
		logger.Warnf(ctx, "stopped source exit could not be recorded")
	}
}
