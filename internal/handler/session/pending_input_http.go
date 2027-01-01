package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func (h *Handler) listRetainedPending(ctx context.Context, c *gin.Context, owned *types.Session) bool {
	lifecycle, ok := h.streamManager.(interfaces.PendingInputLifecycle)
	if !ok {
		return false
	}
	state, err := lifecycle.LookupPendingInput(ctx, owned.ID)
	if err != nil {
		pendingHTTPUnknown(c)
		return true
	}
	reader, strict := h.streamManager.(interface {
		ReadSteerEventsStrict(context.Context, string, string) ([]interfaces.StreamEvent, error)
	})
	source, phase := "", "pending"
	nextAction := "stop_then_resubmit"
	if state != nil {
		if state.Key.TenantID != owned.TenantID || state.Key.OwnerID != owned.UserID ||
			state.Key.SessionID != owned.ID {
			c.JSON(http.StatusForbidden, gin.H{"error": "Pending input is unavailable"})
			return true
		}
		if state.Phase == "stopped" || state.Phase == "complete" {
			live, run, lookupErr := h.streamManager.GetLiveRun(ctx, owned.ID)
			if lookupErr != nil {
				pendingHTTPUnknown(c)
				return true
			}
			if live != "" && !pendingMarkerMatches(state.Key, live, run) {
				return false // A terminal receipt cannot mask a later active queue.
			}
			if live != "" && state.Phase == "stopped" {
				nextAction = "wait_for_stop"
			}
		}
		source, phase = state.Key.SourceMessage, state.Phase
	} else {
		live, _, lookupErr := h.streamManager.GetLiveRun(ctx, owned.ID)
		if lookupErr != nil {
			pendingHTTPUnknown(c)
			return true
		}
		if live == "" {
			return false
		}
		row, lookupErr := h.messageService.GetMessage(ctx, owned.ID, live)
		if lookupErr != nil {
			pendingHTTPUnknown(c)
			return true
		}
		if row == nil || !row.IsCompleted || row.ExecutionContext.KnowledgeEvidenceVerified ||
			row.ExecutionContext.KnowledgeScope == nil {
			return false
		}
		source = live
	}
	if !strict {
		pendingHTTPUnknown(c)
		return true
	}
	rows, err := reader.ReadSteerEventsStrict(ctx, owned.ID, source)
	if err != nil {
		pendingHTTPUnknown(c)
		return true
	}
	if state == nil && len(rows) == 0 {
		return false
	}
	if state != nil && state.Issued {
		_, target, _ := state.Key.IDs()
		more, readErr := reader.ReadSteerEventsStrict(ctx, owned.ID, target)
		if readErr != nil {
			pendingHTTPUnknown(c)
			return true
		}
		seen := make(map[string]bool)
		for _, row := range rows {
			if !steerEventConsumed(row) {
				seen[row.ID] = true
			}
		}
		for _, row := range more {
			if !seen[row.ID] {
				rows = append(rows, row)
				seen[row.ID] = true
			}
		}
	}
	if state != nil {
		after, readErr := lifecycle.LookupPendingInput(ctx, owned.ID)
		if readErr != nil || after == nil || after.Key != state.Key || after.Token != state.Token ||
			after.Phase != state.Phase || after.Issued != state.Issued {
			pendingHTTPUnknown(c)
			return true
		}
	}
	items := pendingSteerQueueItems(rows, nil)
	if state != nil && state.Phase == "complete" && len(items) == 0 {
		return false
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true, "assistant_message_id": source,
		"items": items, "pending_input_state": phase, "next_action": nextAction,
	})
	return true
}

func pendingHTTPUnknown(c *gin.Context) {
	c.JSON(http.StatusServiceUnavailable, gin.H{
		"error": "Pending input could not be verified; reload before continuing",
	})
}

func (h *Handler) stopRetainedPending(ctx context.Context, c *gin.Context, owned *types.Session,
	message *types.Message, stop interfaces.StreamEvent,
) bool {
	lifecycle, ok := h.streamManager.(interfaces.PendingInputLifecycle)
	if !ok {
		return false
	}
	if !access.IsScopedMessage(message) {
		receipt, err := lifecycle.LookupPendingInput(ctx, owned.ID)
		if err != nil {
			pendingHTTPUnknown(c)
			return true
		}
		if receipt == nil || !pendingMarkerMatches(receipt.Key, message.ID, message.RequestID) {
			return false // A normal unscoped turn has no trusted handoff receipt.
		}
		if receipt.Key.TenantID != owned.TenantID || receipt.Key.OwnerID != owned.UserID ||
			receipt.Key.SessionID != owned.ID {
			pendingHTTPUnknown(c)
			return true
		}
	}
	proofs, canSeal := h.messageService.(interfaces.MessageStreamEvidenceService)
	finalizer, canFinalize := h.messageService.(interfaces.MessageFailureTerminalService)
	confirmation, canConfirm := h.streamManager.(interface {
		ConfirmPendingInputStop(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	sourceCompletion, canReadSource := h.streamManager.(interface {
		PendingInputSourceCompleted(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	if !canSeal || !canFinalize || !canConfirm || !canReadSource {
		pendingHTTPUnknown(c)
		return true
	}
	if err := h.confirmStoredRetainedSource(ctx, owned, message, proofs); err != nil {
		pendingHTTPUnknown(c)
		return true
	}
	key := interfaces.PendingInputKey{
		TenantID: owned.TenantID, OwnerID: owned.UserID, SessionID: owned.ID,
		SourceMessage: message.ID, SourceRun: message.RequestID,
	}
	state, handled, err := lifecycle.StopPendingInput(ctx, key, stop)
	if err != nil {
		pendingHTTPUnknown(c)
		return true
	}
	if !handled {
		return false
	}
	if state == nil {
		pendingHTTPUnknown(c)
		return true
	}
	if state.Phase == "complete" {
		if !state.Key.Valid() {
			pendingHTTPUnknown(c)
			return true
		}
		_, target, run := state.Key.IDs()
		row, readErr := proofs.GetMessageStreamAuth(ctx, owned.ID, target)
		if readErr != nil || !pendingStoredSourceSuccess(row, owned.ID, target, run) {
			pendingHTTPUnknown(c)
			return true
		}
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "Message already completed"})
		return true
	}
	sourceCompleted, readErr := sourceCompletion.PendingInputSourceCompleted(ctx, state.Key, state.Token)
	if readErr != nil {
		pendingHTTPUnknown(c)
		return true
	}
	bindings := [][2]string{{state.Key.SourceMessage, state.Key.SourceRun}}
	if state.Key.Valid() {
		_, target, run := state.Key.IDs()
		bindings = append(bindings, [2]string{target, run})
	}
	for _, binding := range bindings {
		row, readErr := proofs.GetMessageStreamAuth(ctx, owned.ID, binding[0])
		if errors.Is(readErr, gorm.ErrRecordNotFound) && !state.Issued && binding[0] != state.Key.SourceMessage {
			continue
		}
		if readErr != nil || row == nil || row.ID != binding[0] || row.SessionID != owned.ID ||
			row.RequestID != binding[1] || row.Role != "assistant" {
			pendingHTTPUnknown(c)
			return true
		}
		if row.ExecutionContext.KnowledgeEvidenceVerified &&
			pendingStoredSourceSuccess(row, owned.ID, binding[0], binding[1]) {
			continue
		}
		if binding[0] == state.Key.SourceMessage && sourceCompleted {
			if !pendingStoredSourceSuccess(row, owned.ID, binding[0], binding[1]) {
				pendingHTTPUnknown(c)
				return true
			}
			continue // The previous successful answer is immutable; only its pending successor is stopped.
		}
		if access.IsScopedMessage(row) {
			if err := proofs.ClearMessageEvidence(ctx, owned.ID, binding[0]); err != nil {
				pendingHTTPUnknown(c)
				return true
			}
		}
		payload, marshalErr := json.Marshal(struct {
			types.MessageExecutionTerminal
			UsagePending bool `json:"usage_pending"`
		}{
			MessageExecutionTerminal: types.MessageExecutionTerminal{
				State: types.MessageExecutionTerminalStateFailed, Code: "cancelled", Stage: "agent_execution",
				StopReason: "parent_cancelled", RequestID: binding[1],
			},
			// Stop is immediate. The server-owned Cut can arrive after this
			// seal; only that accounting may be filled, once, on the same row.
			UsagePending: true,
		})
		if marshalErr != nil {
			pendingHTTPUnknown(c)
			return true
		}
		if finalizer.FinalizeMessageFailure(ctx, owned.ID, binding[0], binding[1], payload) != nil {
			pendingHTTPUnknown(c)
			return true
		}
	}
	confirmed, err := confirmation.ConfirmPendingInputStop(ctx, state.Key, state.Token)
	if err != nil || !confirmed {
		pendingHTTPUnknown(c)
		return true
	}
	messageText := "Generation stopped"
	if state.Issued {
		// Issuance may already have crossed the entry check on another node.
		// The durable fence requests cancellation; it is not an exit ACK.
		messageText = "Stop requested"
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": messageText})
	return true
}

// Reconcile a stored successful result before a Stop can append a source frame.
// Only an exact, already exited, unprepared receipt can acquire this fact. A
// Stop that already won is never reclassified from a later success-style write.
func (h *Handler) confirmStoredRetainedSource(ctx context.Context, owned *types.Session,
	message *types.Message, proofs interfaces.MessageStreamEvidenceService,
) error {
	gate := h.streamManager.(interfaces.PendingInputLifecycle)
	state, err := gate.LookupPendingInput(ctx, owned.ID)
	if err != nil {
		return err
	}
	if state == nil || state.Key.Valid() || state.Phase != "failed" ||
		state.Key.SourceMessage != message.ID || state.Key.SourceRun != message.RequestID {
		return nil
	}
	if state.Key.TenantID != owned.TenantID || state.Key.OwnerID != owned.UserID || state.Key.SessionID != owned.ID {
		return access.ErrForbidden
	}
	row, err := proofs.GetMessageStreamAuth(ctx, owned.ID, message.ID)
	if err != nil {
		return err
	}
	if !pendingStoredSourceSuccess(row, owned.ID, state.Key.SourceMessage, state.Key.SourceRun) {
		return nil
	}
	confirmer, ok := h.streamManager.(interface {
		ConfirmPendingInputSourceCompletion(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	if !ok {
		return errors.New("pending source completion could not be verified")
	}
	confirmed, err := confirmer.ConfirmPendingInputSourceCompletion(ctx, state.Key, state.Token)
	if err != nil {
		return err
	}
	if !confirmed {
		return errors.New("pending source completion changed before stop")
	}
	return nil
}
