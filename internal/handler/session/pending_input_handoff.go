package session

import (
	"context"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

func (s *sseStreamContext) stopByUser() {
	s.userStopped.Store(true)
	s.pendingHandoffMu.Lock()
	stopHandoff := s.pendingHandoffCancel
	s.pendingHandoffMu.Unlock()
	if stopHandoff != nil {
		stopHandoff()
	}
	if s.cancel != nil {
		s.cancel()
	}
}

type steerExitDisposition uint8

const (
	steerExitRetain steerExitDisposition = iota
	steerExitDiscard
	steerExitFollowUp
)

func (h *Handler) steerExitMode(ctx context.Context, req *qaRequestContext, s *sseStreamContext) steerExitDisposition {
	if s.userStopped.Load() {
		return steerExitDiscard
	}
	if s.pendingInputDenied.Load() {
		return steerExitRetain
	}
	if s.pendingInputFailure.Load() {
		reader, ok := h.streamManager.(interfaces.PendingInputClaimer)
		if !ok {
			return steerExitRetain
		}
		stopped, err := reader.PendingInputStopped(ctx, req.sessionID, s.assistantMessage.ID)
		if err != nil {
			return steerExitRetain
		}
		if stopped {
			s.stopByUser()
			return steerExitDiscard
		}
		return steerExitFollowUp
	}
	events, _, err := h.streamManager.GetEvents(ctx, req.sessionID, s.assistantMessage.ID, 0)
	if err != nil {
		return steerExitRetain // Uncertain stop observation cannot authorize handoff.
	}
	for _, frame := range events {
		if frame.Type == types.ResponseType(event.EventStop) {
			s.userStopped.Store(true)
			return steerExitDiscard
		}
	}
	// An unclassified cancellation is never permission to start another run.
	// Keep the user's queue instead of mislabeling every internal seal a stop.
	if s.asyncCtx.Err() != nil && !s.pendingInputFailure.Load() {
		return steerExitRetain
	}
	return steerExitFollowUp
}

// finishAgentQATurn is the real AgentQA defer path. A trusted pending-input
// seal can hand off only through the existing fresh scope admission, message
// persistence and live-run claim. It never restarts the canceled old engine.
func (h *Handler) finishAgentQATurn(ctx context.Context,
	req *qaRequestContext, s *sseStreamContext,
) (next *qaRequestContext) {
	// Classify retention at the actual exit. A FollowUp decision can fail its
	// first fresh authorization before it ever creates a receipt or a child.
	defer func() {
		if next == nil {
			if req.pendingLifecycleKey != nil {
				h.finishPendingExit(ctx, req)
			}
			h.finishPendingSource(ctx, req, s)
		}
	}()
	mode := h.steerExitMode(ctx, req, s)
	if s.pendingInputFailure.Load() || s.pendingInputDenied.Load() || s.asyncCtx.Err() != nil {
		var follow *qaRequestContext
		switch mode {
		case steerExitFollowUp:
			if s.pendingInputFailure.Load() && !s.pendingInputDenied.Load() {
				follow = h.claimPendingInputFollowUp(ctx, req, s)
			}
		case steerExitDiscard:
			injected := map[string]struct{}{}
			if s.steerSink != nil {
				injected = s.steerSink.InjectedIDs()
			}
			h.discardSteerBacklog(ctx, req.sessionID, s.assistantMessage.ID, injected)
		}
		if mode == steerExitDiscard && req.pendingLifecycleKey != nil {
			// The Stop path owns this child's narrow failure persistence. In
			// particular, an unscoped success-style UPDATE could overwrite an
			// already confirmed cancelled terminal with the stale local draft.
			if s.getFailureTerminal() != nil {
				h.persistFailureTerminal(ctx, s)
			}
		} else {
			h.completeStreamAssistantMessage(ctx, s, req.query, req.userMessageID)
		}
		// Keep the source and its retained receipt reachable until an explicit
		// stop or verified completion resolves the pending input.
		return follow
	}
	if req.pendingLifecycleKey != nil {
		// A legacy overwrite claim must not consume the next task before this
		// trusted successor's completed proof is actually persisted.
		h.completeStreamAssistantMessage(ctx, s, req.query, req.userMessageID)
		if !h.finishPendingExit(ctx, req) {
			return nil
		}
		switch h.steerExitMode(ctx, req, s) {
		case steerExitDiscard:
			h.discardSteerBacklog(ctx, req.sessionID, s.assistantMessage.ID, nil)
		case steerExitFollowUp:
			return h.claimPendingInputFollowUp(ctx, req, s)
		}
		return nil
	}
	var follow *qaRequestContext
	claim := func() *qaRequestContext {
		follow, ok := h.claimNextSteerFollowUp(ctx, req, s)
		if !ok {
			follow, _ = h.claimNextSteerFollowUp(ctx, req, s)
		}
		return follow
	}
	switch mode {
	case steerExitDiscard:
		injected := map[string]struct{}{}
		if s.steerSink != nil {
			injected = s.steerSink.InjectedIDs()
		}
		h.discardSteerBacklog(ctx, req.sessionID, s.assistantMessage.ID, injected)
	case steerExitFollowUp:
		follow = claim() // Claim the new live marker before completing the old row.
	}
	h.completeStreamAssistantMessage(ctx, s, req.query, req.userMessageID)
	if follow == nil && mode == steerExitFollowUp && h.steerExitMode(ctx, req, s) == steerExitFollowUp {
		follow = claim() // Preserve the original late-arrival sweep.
	}
	if follow != nil {
		last := h.steerExitMode(ctx, req, s)
		if last == steerExitDiscard {
			// A confirmed stop still wins before a new engine starts.
			h.discardSteerBacklog(ctx, follow.sessionID, follow.assistantMessage.ID, nil)
			_ = h.streamManager.ClearLiveRun(ctx, follow.sessionID, follow.assistantMessage.ID)
			h.rollbackTurnMessages(ctx, follow, true, true)
			follow = nil
		} else if last != steerExitFollowUp || s.asyncCtx.Err() != nil ||
			s.pendingInputFailure.Load() || s.pendingInputDenied.Load() {
			// Unknown observation or an internal cancellation cannot approve a
			// legacy overwrite claim. Preserve its rows/queue; never auto-start.
			follow = nil
		}
	}
	return follow
}
