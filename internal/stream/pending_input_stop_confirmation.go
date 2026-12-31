package stream

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// PendingInputStopReady reads the receipt fence even if the live marker expired.
func (m *MemoryStreamManager) PendingInputStopReady(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	return pendingStopReady(state), nil
}

// PendingInputStopReady never treats marker expiry as a persistence or exit ACK.
func (r *RedisStreamManager) PendingInputStopReady(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	return pendingStopReady(state), nil
}

// PendingInputSourceCompleted preserves a verified previous completion when its
// receipt becomes the source of a new handoff. It is not an authorization grant.
func (m *MemoryStreamManager) PendingInputSourceCompleted(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	return state.SourceCompleted, nil
}

// PendingInputSourceCompleted reads only the same bound completion fact.
func (r *RedisStreamManager) PendingInputSourceCompleted(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	return state.SourceCompleted, nil
}

// RetainPendingInputSourceExit keeps the owning source's actual exit on the
// existing receipt slot before Stop exists. It consumes nothing and starts no
// child. The source queue and both marker IDs still have to match.
func (m *MemoryStreamManager) RetainPendingInputSourceExit(ctx context.Context, key interfaces.PendingInputKey) error {
	return m.RetainPendingInputSourceResult(ctx, key, false)
}

// RetainPendingInputSourceResult records exit separately from a bound SQL
// success observed by the owning teardown. False never erases a known success.
func (m *MemoryStreamManager) RetainPendingInputSourceResult(ctx context.Context,
	key interfaces.PendingInputKey, completed bool,
) error {
	if key.TenantID == 0 || key.SessionID == "" || key.SourceMessage == "" || key.SourceRun == "" || key.EventID != "" {
		return errPendingHandoff
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	previous := m.pendingInputs[key.SessionID]
	if previous != nil && (previous.Key.TenantID != key.TenantID || previous.Key.OwnerID != key.OwnerID ||
		previous.Key.SessionID != key.SessionID) {
		return errPendingHandoff
	}
	if previous != nil && samePendingSource(previous.Key, key) && previous.Key.EventID == "" {
		previous.ExitRecorded = true
		if previous.Phase == "stopped" {
			return m.releasePendingTerminal(previous)
		}
		previous.SourceCompleted = previous.SourceCompleted || completed
		return nil
	}
	if previous != nil && previous.Phase != "complete" && !pendingStopReady(previous) {
		return nil
	}
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID != "" &&
		(marker.assistantMessageID != key.SourceMessage || marker.requestID != key.SourceRun) {
		return nil
	}
	source := m.streams[key.SessionID][key.SourceMessage]
	if source == nil {
		return nil
	}
	source.mu.RLock()
	raw, err := memorySteerRaw(source)
	source.mu.RUnlock()
	if err != nil {
		return err
	}
	awaiting, err := pendingRowsAwaiting(raw)
	if err != nil || !awaiting {
		return err
	}
	if m.pendingInputs == nil {
		m.pendingInputs = make(map[string]*pendingLifecycleReceipt)
	}
	m.pendingInputs[key.SessionID] = &pendingLifecycleReceipt{
		PendingInputState: interfaces.PendingInputState{Key: key, Phase: "failed"}, ExitRecorded: true,
		SourceCompleted: completed || pendingCompletedSource(previous, key),
	}
	return nil
}

// RetainPendingInputSourceExit atomically merges an unprepared source exit with
// a concurrent Stop. Unrelated active receipts and rebound markers are retained.
func (r *RedisStreamManager) RetainPendingInputSourceExit(ctx context.Context, key interfaces.PendingInputKey) error {
	return r.RetainPendingInputSourceResult(ctx, key, false)
}

// RetainPendingInputSourceResult merges only the matching source's exit and
// stored completion; a Stop that already won cannot be changed into success.
func (r *RedisStreamManager) RetainPendingInputSourceResult(ctx context.Context,
	key interfaces.PendingInputKey, completed bool,
) error {
	if key.TenantID == 0 || key.SessionID == "" || key.SourceMessage == "" || key.SourceRun == "" || key.EventID != "" {
		return errPendingHandoff
	}
	previous, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return err
	}
	if previous != nil && (previous.Key.TenantID != key.TenantID || previous.Key.OwnerID != key.OwnerID ||
		previous.Key.SessionID != key.SessionID) {
		return errPendingHandoff
	}
	state := &pendingLifecycleReceipt{
		PendingInputState: interfaces.PendingInputState{Key: key, Phase: "failed"}, ExitRecorded: true,
	}
	cmd := stoppedExitVariants(state)
	cmd["previous"], cmd["key"] = "", key
	cmd["completed"] = completed || pendingCompletedSource(previous, key)
	if previous != nil {
		cmd["previous"] = previous.StorageRaw
	}
	cmd["retained"] = encodedPendingState(state)
	state.SourceCompleted = true
	cmd["retainedCompleted"] = encodedPendingState(state)
	_, err = r.pendingAction(ctx, key, "retain_source_exit", cmd)
	return err
}

// ConfirmPendingInputSourceCompletion reconciles a fresh SQL success only with
// an already recorded unprepared exit. It grants neither exit nor Stop release.
func (m *MemoryStreamManager) ConfirmPendingInputSourceCompletion(ctx context.Context,
	key interfaces.PendingInputKey, token string,
) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token || key.Valid() || !state.ExitRecorded {
		return false, errPendingHandoff
	}
	if state.SourceCompleted {
		return true, nil
	}
	if state.Phase != "failed" {
		return false, nil
	}
	state.SourceCompleted = true
	return true, nil
}

// ConfirmPendingInputSourceCompletion preserves the same exact Redis receipt
// and refuses a later Stop or any other binding that won before reconciliation.
func (r *RedisStreamManager) ConfirmPendingInputSourceCompletion(ctx context.Context,
	key interfaces.PendingInputKey, token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token || key.Valid() || !state.ExitRecorded {
		return false, errPendingHandoff
	}
	cmd := stoppedExitVariants(state)
	cmd["key"], cmd["token"] = key, token
	state.SourceCompleted = true
	cmd["retainedCompleted"] = encodedPendingState(state)
	return r.pendingAction(ctx, key, "confirm_source_complete", cmd)
}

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
