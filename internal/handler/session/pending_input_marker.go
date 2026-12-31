package session

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

func (h *Handler) releaseAgentMarker(ctx context.Context, session, message, request string) error {
	if request == "" {
		return nil // Historical rows without a binding cannot release a new run.
	}
	if release, ok := h.streamManager.(interfaces.PendingInputClaimer); ok {
		return release.ReleasePendingInputSource(ctx, session, message, request)
	}
	// Legacy managers have no handoff capability and retain their original path.
	return h.streamManager.ClearLiveRun(ctx, session, message)
}

func pendingMarkerMatches(key interfaces.PendingInputKey, message, request string) bool {
	_, target, run := key.IDs()
	return key.SourceMessage == message && key.SourceRun == request ||
		key.Valid() && target == message && run == request
}

func (h *Handler) retainPendingSource(ctx context.Context, session, message, request string, row *types.Message) error {
	lifecycle, ok := h.streamManager.(interfaces.PendingInputLifecycle)
	if !ok {
		return nil
	}
	state, err := lifecycle.LookupPendingInput(ctx, session)
	if err != nil {
		return err
	}
	if state != nil && pendingMarkerMatches(state.Key, message, request) {
		if state.Phase == "prepared" || state.Phase == "failed" ||
			state.Phase == "issued" && (row == nil || row.IsCompleted) ||
			state.Phase == "stopped" && state.Issued {
			return errors.NewConflictError("Pending input needs review before changing its source queue")
		}
	}
	if row == nil {
		return errors.NewServiceUnavailableError("Running turn could not be verified")
	}
	if row.RequestID != "" && row.RequestID != request {
		return errors.NewConflictError("The active turn changed; retry after reloading")
	}
	if row.IsCompleted && row.RequestID == "" {
		return errors.NewServiceUnavailableError("Completed turn binding could not be verified")
	}
	if !row.IsCompleted || !access.IsScopedMessage(row) {
		return nil
	}
	reader, ok := h.streamManager.(interface {
		ReadSteerEventsStrict(context.Context, string, string) ([]interfaces.StreamEvent, error)
	})
	if !ok {
		return errors.NewServiceUnavailableError("Pending input could not be verified")
	}
	rows, err := reader.ReadSteerEventsStrict(ctx, session, message)
	if err != nil {
		return err
	}
	for _, item := range rows {
		consumed, present := item.Data[steerDataConsumed]
		if present {
			if _, valid := consumed.(bool); !valid {
				return errors.NewServiceUnavailableError("Pending input is unknown")
			}
		}
		if !steerEventConsumed(item) {
			return errors.NewConflictError("Pending input needs review before changing its source queue")
		}
	}
	return nil
}
