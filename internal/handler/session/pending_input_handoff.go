package session

import (
	"context"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

func (s *sseStreamContext) stopByUser() {
	s.userStopped.Store(true)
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
) *qaRequestContext {
	mode := h.steerExitMode(ctx, req, s)
	var follow *qaRequestContext
	claim := func() *qaRequestContext {
		follow, ok := h.claimNextSteerFollowUp(ctx, req, s)
		if !ok {
			follow, _ = h.claimNextSteerFollowUp(ctx, req, s)
		}
		return follow
	}
	if mode == steerExitDiscard {
		injected := map[string]struct{}{}
		if s.steerSink != nil {
			injected = s.steerSink.InjectedIDs()
		}
		h.discardSteerBacklog(ctx, req.sessionID, s.assistantMessage.ID, injected)
	} else if mode == steerExitFollowUp {
		follow = claim() // Claim the new live marker before completing the old row.
	}
	h.completeStreamAssistantMessage(ctx, s, req.query, req.userMessageID)
	if follow == nil && mode == steerExitFollowUp && h.steerExitMode(ctx, req, s) == steerExitFollowUp {
		follow = claim() // Preserve the original late-arrival sweep.
	}
	if follow != nil && h.steerExitMode(ctx, req, s) == steerExitDiscard {
		// A real stop observed while claim/persistence ran still wins before
		// the new engine starts. No possibly-created model request is replayed.
		h.discardSteerBacklog(ctx, follow.sessionID, follow.assistantMessage.ID, nil)
		_ = h.streamManager.ClearLiveRun(ctx, follow.sessionID, follow.assistantMessage.ID)
		h.rollbackTurnMessages(ctx, follow, true, true)
		follow = nil
	}
	if err := h.streamManager.ClearLiveRun(ctx, req.sessionID, s.assistantMessage.ID); err != nil {
		logger.Warnf(ctx, "live run cleanup failed for session %s: %v", req.sessionID, err)
	}
	return follow
}
