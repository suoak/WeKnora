package stream

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// ConfirmPendingInputStop acknowledges only successful SQL sealing and failure
// persistence for this exact receipt. It is separate from the Stop fence and
// the owning invocation's exit; neither of those facts implies SQL success.
func (m *MemoryStreamManager) ConfirmPendingInputStop(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	if state.Phase == "complete" {
		return true, nil
	}
	if state.Phase != "stopped" {
		return false, nil
	}
	state.StopPersisted = true
	return true, m.releasePendingTerminal(state)
}

// ConfirmPendingInputStop merges SQL acknowledgement with a concurrent trusted
// exit in the same Redis transaction; unknown replies never grant a new start.
func (r *RedisStreamManager) ConfirmPendingInputStop(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	cmd := stoppedExitVariants(state)
	cmd["key"], cmd["token"] = key, token
	return r.pendingAction(ctx, key, "confirm_stop", cmd)
}

// FinishPendingInputSource records the real exit of an ordinary source fenced
// before preparation. A UI marker cleanup cannot manufacture this fact. Child
// receipts must use their token-bound FinishPendingInput instead.
func (m *MemoryStreamManager) FinishPendingInputSource(ctx context.Context, session, message, request string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	state := m.pendingInputs[session]
	if state == nil || state.Phase != "stopped" || state.Token != "" || state.Key.EventID != "" ||
		state.Key.SourceMessage != message || state.Key.SourceRun != request {
		return nil
	}
	state.ExitRecorded = true
	return m.releasePendingTerminal(state)
}

// FinishPendingInputSource is the Redis counterpart of the owning source exit.
func (r *RedisStreamManager) FinishPendingInputSource(ctx context.Context, session, message, request string) error {
	state, err := r.lookupPendingReceipt(ctx, session)
	if err != nil {
		return err
	}
	if state == nil || state.Phase != "stopped" || state.Token != "" || state.Key.EventID != "" ||
		state.Key.SourceMessage != message || state.Key.SourceRun != request {
		return nil
	}
	cmd := stoppedExitVariants(state)
	cmd["key"], cmd["token"] = state.Key, state.Token
	_, err = r.pendingAction(ctx, state.Key, "finish_source", cmd)
	return err
}

func pendingStopBlocksRelease(state *pendingLifecycleReceipt, message, request string) bool {
	if state == nil || state.Phase != "stopped" || pendingStopReady(state) {
		return false
	}
	_, target, run := state.Key.IDs()
	return state.Key.SourceMessage == message && state.Key.SourceRun == request ||
		state.Key.Valid() && target == message && run == request
}
