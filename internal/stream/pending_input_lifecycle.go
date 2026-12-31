package stream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/redis/go-redis/v9"
)

var (
	_ interfaces.PendingInputLifecycle = (*MemoryStreamManager)(nil)
	_ interfaces.PendingInputLifecycle = (*RedisStreamManager)(nil)
)

func pendingDigest(raw []string) string {
	encoded, _ := json.Marshal(raw)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// A private receipt fact, not an authorization or provider acknowledgement.
// Only the owning invocation's Finish records that it cannot enter QA again.
// Missing old metadata stays unknown; Memory never fabricates StorageRaw.
type pendingLifecycleReceipt struct {
	interfaces.PendingInputState
	ExitRecorded    bool `json:"exit_recorded,omitempty"`
	StopPersisted   bool `json:"stop_persisted,omitempty"`
	SourceCompleted bool `json:"source_completed,omitempty"`
}

func pendingCompletedSource(previous *pendingLifecycleReceipt, key interfaces.PendingInputKey) bool {
	if previous == nil || previous.Phase != "complete" || !previous.ExitRecorded ||
		previous.Key.TenantID != key.TenantID || previous.Key.OwnerID != key.OwnerID ||
		previous.Key.SessionID != key.SessionID {
		return false
	}
	_, target, run := previous.Key.IDs()
	return previous.Key.Valid() && target == key.SourceMessage && run == key.SourceRun
}

// A Stop fence and invocation exit do not prove that SQL evidence was sealed
// and the failure terminal persisted. A prepared child cannot enter after Stop;
// an unregistered source, however, still needs its actual owning exit.
func pendingStopReady(state *pendingLifecycleReceipt) bool {
	return state.Phase == "stopped" && state.StopPersisted &&
		(state.ExitRecorded || state.Key.Valid() && !state.Issued)
}

func copyPendingState(receipt *pendingLifecycleReceipt) *interfaces.PendingInputState {
	if receipt == nil {
		return nil
	}
	state := receipt.PendingInputState
	state.Selected = slices.Clone(state.Selected)
	return &state
}

func encodedExitReceipt(receipt *pendingLifecycleReceipt, phase string, issued, exited bool) string {
	detached := *receipt
	detached.Phase, detached.Issued, detached.ExitRecorded = phase, issued, exited
	raw, _ := json.Marshal(detached)
	return string(raw)
}

func preparedState(key interfaces.PendingInputKey, token string, snapshot, backlog []interfaces.StreamEvent) (
	*pendingLifecycleReceipt, []string, error,
) {
	_, target, _ := key.IDs()
	if token == "" || target == key.SourceMessage {
		return nil, nil, errPendingHandoff
	}
	raw, _, _, err := pendingTransfer(key, snapshot, backlog)
	if err != nil {
		return nil, nil, err
	}
	state := &pendingLifecycleReceipt{PendingInputState: interfaces.PendingInputState{
		Key: key, Token: token, Phase: "prepared", Digest: pendingDigest(raw),
	}}
	for _, row := range backlog {
		state.Selected = append(state.Selected, row.ID)
	}
	return state, raw, nil
}

func pendingRows(raw []string) ([]interfaces.StreamEvent, error) {
	rows := make([]interfaces.StreamEvent, 0, len(raw))
	for _, item := range raw {
		row, err := strictSteerRecord([]byte(item))
		if err != nil {
			return nil, err
		}
		row.SteerSnapshotRaw = item
		rows = append(rows, row)
	}
	return rows, nil
}

func pendingStartPayload(state *pendingLifecycleReceipt, raw []string) ([]string, []string, error) {
	if pendingDigest(raw) != state.Digest {
		return nil, nil, errPendingHandoff
	}
	rows, err := pendingRows(raw)
	if err != nil {
		return nil, nil, err
	}
	selected := make([]interfaces.StreamEvent, 0, len(state.Selected))
	for _, id := range state.Selected {
		found := false
		for _, row := range rows {
			if row.ID == id {
				selected = append(selected, row)
				found = true
				break
			}
		}
		if !found {
			return nil, nil, errPendingHandoff
		}
	}
	_, source, destination, err := pendingTransfer(state.Key, rows, selected)
	if err != nil {
		return nil, nil, err
	}
	// Keep the unacknowledged first task visible on its source. It is already
	// the successor's user input, and is never also injected on its queue.
	for i, row := range rows {
		if row.ID == state.Key.EventID {
			source[i] = raw[i]
		}
	}
	return source, destination[1:], nil
}

func pendingStopPayload(raw []string, request string) []string {
	out := slices.Clone(raw)
	for i, item := range raw {
		if marked, err := markPendingTransfer(item, request, false); err == nil {
			out[i] = marked
		}
	}
	return out
}

func memorySteerRaw(stream *memoryStreamData) ([]string, error) {
	raw := make([]string, 0, len(stream.steerEvents))
	for _, row := range stream.steerEvents {
		encoded, err := json.Marshal(row)
		if err != nil {
			return nil, errPendingHandoff
		}
		raw = append(raw, string(encoded))
	}
	return raw, nil
}

func memoryPendingStopped(stream *memoryStreamData) (bool, error) {
	for _, row := range stream.events {
		if _, err := json.Marshal(row); err != nil || row.Type == "" {
			return false, errPendingHandoff
		}
		if row.Type == types.ResponseType("stop") {
			return true, nil
		}
	}
	return false, nil
}

func pendingRowsAwaiting(raw []string) (bool, error) {
	for _, item := range raw {
		row, err := strictSteerRecord([]byte(item))
		if err != nil {
			return false, err
		}
		value, present := row.Data["consumed"]
		if present {
			if _, valid := value.(bool); !valid {
				return false, errPendingHandoff
			}
		}
		if value != true {
			return true, nil
		}
	}
	return false, nil
}

func samePendingSource(a, b interfaces.PendingInputKey) bool {
	return a.TenantID == b.TenantID && a.OwnerID == b.OwnerID && a.SessionID == b.SessionID &&
		a.SourceMessage == b.SourceMessage && a.SourceRun == b.SourceRun
}

func validPendingState(state *interfaces.PendingInputState, session string) bool {
	key := state.Key
	if key.SessionID != session || key.TenantID == 0 || key.SourceMessage == "" || key.SourceRun == "" {
		return false
	}
	switch state.Phase {
	case "stopped", "failed":
		// An owner stop may fence the source before any task is prepared.
		if key.EventID == "" {
			return !state.Issued && state.Token == "" && len(state.Selected) == 0
		}
	case "prepared", "issued", "complete":
	default:
		return false
	}
	if !key.Valid() || state.Token == "" || len(state.Selected) == 0 || state.Selected[0] != key.EventID {
		return false
	}
	digest, err := hex.DecodeString(state.Digest)
	if err != nil || len(digest) != sha256.Size {
		return false
	}
	seen := make(map[string]bool, len(state.Selected))
	for _, id := range state.Selected {
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return (state.Phase != "issued" && state.Phase != "complete" || state.Issued) &&
		(state.Phase != "prepared" || !state.Issued)
}

// LookupPendingInput is a detached, read-only retained receipt.
func (m *MemoryStreamManager) LookupPendingInput(ctx context.Context, session string) (
	*interfaces.PendingInputState, error,
) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return copyPendingState(m.pendingInputs[session]), nil
}

// PreparePendingInput only reserves the inspected source; it writes no history,
// consumes no task, and does not publish a destination as a running model.
func (m *MemoryStreamManager) PreparePendingInput(ctx context.Context, key interfaces.PendingInputKey, token string,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	state, expected, err := preparedState(key, token, snapshot, backlog)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if previous := m.pendingInputs[key.SessionID]; previous != nil {
		if previous.Phase == "stopped" && !pendingStopReady(previous) {
			return false, nil
		}
		if samePendingSource(previous.Key, key) || previous.Phase != "complete" && previous.Phase != "stopped" {
			return false, nil
		}
		state.SourceCompleted = pendingCompletedSource(previous, key)
	}
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID != key.SourceMessage || marker.requestID != key.SourceRun {
		return false, nil
	}
	source := m.streams[key.SessionID][key.SourceMessage]
	if source == nil {
		return false, nil
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if stopped, err := memoryPendingStopped(source); err != nil || stopped {
		return false, err
	}
	actual, err := memorySteerRaw(source)
	if err != nil {
		return false, err
	}
	if !slices.Equal(actual, expected) {
		return false, nil
	}
	if m.pendingInputs == nil {
		m.pendingInputs = make(map[string]*pendingLifecycleReceipt)
	}
	m.pendingInputs[key.SessionID] = state
	return true, nil
}

// StartPendingInput shares the state lock with StopPendingInput. Only a definite
// winner may enter QA; an issued receipt is not proof the provider was reached.
func (m *MemoryStreamManager) StartPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token || state.Phase != "prepared" {
		return false, nil
	}
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID != key.SourceMessage || marker.requestID != key.SourceRun {
		return false, nil
	}
	source := m.streams[key.SessionID][key.SourceMessage]
	if source == nil {
		return false, errPendingHandoff
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	_, target, run := key.IDs()
	dest := m.streams[key.SessionID][target]
	if dest == nil {
		dest = &memoryStreamData{}
	}
	dest.mu.Lock()
	defer dest.mu.Unlock()
	for _, stream := range []*memoryStreamData{source, dest} {
		if stopped, err := memoryPendingStopped(stream); err != nil || stopped {
			return false, err
		}
	}
	if len(dest.steerEvents) != 0 {
		return false, errPendingHandoff
	}
	raw, err := memorySteerRaw(source)
	if err != nil {
		return false, err
	}
	updated, moved, err := pendingStartPayload(state, raw)
	if err != nil {
		return false, err
	}
	sourceRows, err := pendingRows(updated)
	if err != nil {
		return false, err
	}
	destRows, err := pendingRows(moved)
	if err != nil {
		return false, err
	}
	source.steerEvents, dest.steerEvents = sourceRows, destRows
	m.streams[key.SessionID][target] = dest
	m.liveRuns[key.SessionID] = liveRunMarker{assistantMessageID: target, requestID: run}
	state.Phase, state.Issued = "issued", true
	return true, nil
}

// FinishPendingInput retains a failed/unknown task for an explicit owner action.
// Only a verified successful completion acknowledges its first source event.
func (m *MemoryStreamManager) FinishPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string, success bool,
) error {
	if !key.Valid() || token == "" {
		return errPendingHandoff
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token {
		return errPendingHandoff
	}
	if state.Phase == "stopped" || state.Phase == "complete" {
		state.ExitRecorded = true
		return m.releasePendingTerminal(state)
	}
	// Exit is independent of whether successful acknowledgement can be stored.
	state.ExitRecorded, state.Phase = true, "failed"
	if success {
		if !state.Issued {
			return errPendingHandoff
		}
		source := m.streams[key.SessionID][key.SourceMessage]
		if source == nil {
			return errPendingHandoff
		}
		source.mu.Lock()
		defer source.mu.Unlock()
		for i, row := range source.steerEvents {
			if row.ID == key.EventID {
				raw, err := json.Marshal(row)
				if err != nil {
					return errPendingHandoff
				}
				marked, err := markPendingTransfer(string(raw), key.SourceRun, false)
				if err != nil {
					return err
				}
				rows, err := pendingRows([]string{marked})
				if err != nil {
					return err
				}
				source.steerEvents[i] = rows[0]
				state.Phase = "complete"
				return m.releasePendingTerminal(state)
			}
		}
		return errPendingHandoff
	}
	return nil
}

// Called under m.mu: only a terminal binding may release its exact marker.
// A healthy completion with further queued input retains the source for the
// next atomic preparation, rather than dropping that input between turns.
func (m *MemoryStreamManager) releasePendingTerminal(state *pendingLifecycleReceipt) error {
	if state.Phase == "stopped" && !pendingStopReady(state) {
		return nil
	}
	key := state.Key
	_, target, run := key.IDs()
	if state.Phase == "complete" {
		if stream := m.streams[key.SessionID][target]; stream != nil {
			stream.mu.RLock()
			raw, err := memorySteerRaw(stream)
			stream.mu.RUnlock()
			if err != nil {
				return err
			}
			awaiting, err := pendingRowsAwaiting(raw)
			if err != nil || awaiting {
				return err
			}
		}
	}
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID == key.SourceMessage && marker.requestID == key.SourceRun ||
		marker.assistantMessageID == target && marker.requestID == run {
		delete(m.liveRuns, key.SessionID)
	}
	return nil
}

// ConfirmPendingInputStartup checks the committed fence after Start returns.
// A stop ordered after this check remains a cancellation request, not proof
// that a provider/function invocation has physically exited.
func (m *MemoryStreamManager) ConfirmPendingInputStartup(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state == nil || state.Key != key || state.Token != token || state.Phase != "issued" || !state.Issued {
		return false, nil
	}
	_, target, run := key.IDs()
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID != target || marker.requestID != run {
		return false, nil
	}
	for _, id := range []string{key.SourceMessage, target} {
		stream := m.streams[key.SessionID][id]
		if stream == nil {
			return false, errPendingHandoff
		}
		stream.mu.RLock()
		stopped, err := memoryPendingStopped(stream)
		stream.mu.RUnlock()
		if err != nil || stopped {
			return false, err
		}
	}
	return true, ctx.Err()
}

// StopPendingInput also handles a sealed source whose queued task has not yet
// been prepared. Both source and target stops are durable before it returns.
func (m *MemoryStreamManager) StopPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	stop interfaces.StreamEvent,
) (*interfaces.PendingInputState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	state := m.pendingInputs[key.SessionID]
	if state != nil {
		_, target, run := state.Key.IDs()
		owns := state.Key.TenantID == key.TenantID && state.Key.OwnerID == key.OwnerID
		related := samePendingSource(state.Key, key) || key.SourceMessage == target && key.SourceRun == run
		if !owns || !related {
			if !owns || state.Phase != "complete" && state.Phase != "stopped" {
				return nil, false, nil
			}
			if state.Phase == "stopped" && !pendingStopReady(state) {
				return nil, false, nil
			}
			state = nil
		}
	}
	newSource := state == nil
	if state != nil && state.Phase == "complete" {
		return copyPendingState(state), true, nil // A late Stop cannot rewrite committed success.
	}
	if state != nil {
		marker := m.liveRuns[key.SessionID]
		_, target, run := state.Key.IDs()
		conflict := marker.assistantMessageID == state.Key.SourceMessage && marker.requestID != state.Key.SourceRun ||
			marker.assistantMessageID == target && marker.requestID != run
		if conflict {
			if pendingStopReady(state) {
				return copyPendingState(state), true, nil
			}
			return nil, false, errPendingHandoff
		}
	}
	if newSource {
		marker := m.liveRuns[key.SessionID]
		if marker.assistantMessageID != key.SourceMessage || marker.requestID != key.SourceRun {
			return nil, false, nil
		}
		state = &pendingLifecycleReceipt{PendingInputState: interfaces.PendingInputState{Key: key, Phase: "stopped"}}
	}
	source := m.streams[key.SessionID][state.Key.SourceMessage]
	if source == nil {
		return nil, false, nil
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if len(source.steerEvents) == 0 && newSource {
		return nil, false, nil
	}
	streams := []*memoryStreamData{source}
	if state.Key.Valid() {
		_, target, _ := state.Key.IDs()
		dest := m.streams[key.SessionID][target]
		if dest != nil {
			dest.mu.Lock()
			defer dest.mu.Unlock()
			streams = append(streams, dest)
		}
	}
	for _, stream := range streams {
		for i, row := range stream.steerEvents {
			raw, err := json.Marshal(row)
			if err != nil {
				continue
			} // The stop fence is still installed for unreadable input.
			marked, err := markPendingTransfer(string(raw), state.Key.SourceRun, false)
			if err != nil {
				continue
			}
			rows, err := pendingRows([]string{marked})
			if err == nil {
				stream.steerEvents[i] = rows[0]
			}
		}
		if stream != source || !state.SourceCompleted {
			stream.events = append(stream.events, stop)
		}
	}
	state.Phase = "stopped"
	if m.pendingInputs == nil {
		m.pendingInputs = make(map[string]*pendingLifecycleReceipt)
	}
	m.pendingInputs[key.SessionID] = state
	if pendingStopReady(state) {
		if err := m.releasePendingTerminal(state); err != nil {
			return nil, false, err
		}
	}
	return copyPendingState(state), true, nil
}

func (r *RedisStreamManager) pendingStateKey(session string) string {
	return r.buildLiveRunKey(session) + ":pending-input"
}

var dropPendingReceiptCAS = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
return 1
`)

func (r *RedisStreamManager) dropPendingReceipt(ctx context.Context, session string,
	deleted map[string]struct{},
) error {
	state, err := r.LookupPendingInput(ctx, session)
	if err != nil || state == nil {
		return err
	}
	_, target, _ := state.Key.IDs()
	_, sourceDeleted := deleted[state.Key.SourceMessage]
	_, targetDeleted := deleted[target]
	if !sourceDeleted && !targetDeleted {
		return nil
	}
	return dropPendingReceiptCAS.Run(ctx, r.client, []string{r.pendingStateKey(session)}, state.StorageRaw).Err()
}

// LookupPendingInput never extends retention or changes queue delivery.
func (r *RedisStreamManager) LookupPendingInput(ctx context.Context, session string) (
	*interfaces.PendingInputState, error,
) {
	receipt, err := r.lookupPendingReceipt(ctx, session)
	return copyPendingState(receipt), err
}

func (r *RedisStreamManager) lookupPendingReceipt(ctx context.Context, session string) (
	*pendingLifecycleReceipt, error,
) {
	raw, err := r.client.Get(ctx, r.pendingStateKey(session)).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt pendingLifecycleReceipt
	if json.Unmarshal([]byte(raw), &receipt) != nil || !validPendingState(&receipt.PendingInputState, session) ||
		receipt.ExitRecorded && (receipt.Phase == "prepared" || receipt.Phase == "issued") ||
		receipt.Phase == "failed" && receipt.Key.EventID == "" && !receipt.ExitRecorded {
		return nil, errPendingHandoff
	}
	receipt.StorageRaw = raw
	return &receipt, nil
}

// PendingInputExitRecorded returns only the exact receipt's trusted exit fact.
func (m *MemoryStreamManager) PendingInputExitRecorded(ctx context.Context, key interfaces.PendingInputKey,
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
	return state.ExitRecorded, nil
}

// PendingInputExitRecorded reads the same typed control fact without renewing TTL.
func (r *RedisStreamManager) PendingInputExitRecorded(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token {
		return false, errPendingHandoff
	}
	return state.ExitRecorded, nil
}

var pendingLifecycleCAS = redis.NewScript(`
local mode = ARGV[1]
local cmd = cjson.decode(ARGV[2])
local raw = redis.call('GET', KEYS[1])
local state = nil
if raw then
  local ok, value = pcall(cjson.decode, raw)
  if not ok or type(value) ~= 'table' or type(value.key) ~= 'table' then return -1 end
  state = value
end
local function same_source(a,b)
  return a.TenantID == b.TenantID and a.OwnerID == b.OwnerID and a.SessionID == b.SessionID
    and a.SourceMessage == b.SourceMessage and a.SourceRun == b.SourceRun
end
local function exact(key, expected)
  local rows = redis.call('LRANGE', key, 0, -1)
  if #rows ~= #expected then return false end
  for i,v in ipairs(rows) do if v ~= expected[i] then return false end end
  return true
end
local function stopped(key)
  for _,v in ipairs(redis.call('LRANGE',key,0,-1)) do
    local ok,e = pcall(cjson.decode,v)
    if not ok or type(e) ~= 'table' or type(e.type) ~= 'string' then return nil end
    if e.type == 'stop' then return true end
  end
  return false
end
local markerRaw = redis.call('GET',KEYS[2])
local marker = nil
if markerRaw then
  local ok,value = pcall(cjson.decode,markerRaw)
  if not ok or type(value) ~= 'table' then return -1 end
  marker = value
end
local function source_marker(key)
  return marker and marker.assistant_message_id == key.SourceMessage and marker.request_id == key.SourceRun
end
local function release_matching(key)
  if source_marker(key) or marker and marker.assistant_message_id == cmd.target
      and marker.request_id == cmd.targetRun then
    redis.call('DEL',KEYS[2])
  end
end
local function queue_awaiting(key)
  for _,v in ipairs(redis.call('LRANGE',key,0,-1)) do
    local ok,e = pcall(cjson.decode,v)
    if not ok or type(e) ~= 'table' or e.type ~= 'steer' or type(e.data) ~= 'table' then return nil end
    if type(e.id) ~= 'string' or e.id == '' then return nil end
    if e.data.consumed ~= nil and type(e.data.consumed) ~= 'boolean' then return nil end
    if e.data.consumed ~= true then return true end
  end
  return false
end
local function stop_ready(value,exited,persisted)
  return value.phase == 'stopped' and persisted == true and
    (exited == true or value.key.EventID ~= nil and value.key.EventID ~= '' and value.issued ~= true)
end
if mode == 'prepare' then
  if (raw or '') ~= cmd.previous then return -2 end
  if state and (same_source(state.key,cmd.key) or state.phase ~= 'complete' and state.phase ~= 'stopped') then
    return 0
  end
  if state and state.phase == 'stopped' and not stop_ready(state,state.exit_recorded,state.stop_persisted) then
    return 0
  end
  if not source_marker(cmd.key) then return 0 end
  local stop = stopped(KEYS[3])
  if stop == nil then return -1 end
  if stop or not exact(KEYS[4],cmd.expected) then return 0 end
  redis.call('SET',KEYS[1],cmd.state,'PX',cmd.ttl)
  return 1
end
local function same_selection(a,b)
  if type(a) ~= 'table' or type(b) ~= 'table' then return a == b end
  if #a ~= #b then return false end
  for i,v in ipairs(a) do if v ~= b[i] then return false end end
  return true
end
local function same_receipt()
  return state and state.token == cmd.token and same_source(state.key,cmd.key)
    and state.key.EventID == cmd.key.EventID and state.digest == cmd.receiptDigest
    and same_selection(state.selected,cmd.receiptSelected)
end
local function valid_exit()
  return (state.exit_recorded == nil or type(state.exit_recorded) == 'boolean') and
    (state.stop_persisted == nil or type(state.stop_persisted) == 'boolean')
end
local function stop_receipt(issued,exited,persisted,completed)
  local bits = 0
  if issued == true then bits = bits+4 end
  if exited == true then bits = bits+2 end
  if persisted == true then bits = bits+1 end
  if completed == true then bits = bits+8 end
  return cmd['stopped'..bits]
end
if mode == 'retain_source_exit' then
  if state and (state.key.TenantID ~= cmd.key.TenantID or state.key.OwnerID ~= cmd.key.OwnerID
      or state.key.SessionID ~= cmd.key.SessionID) then return -2 end
  if state and same_source(state.key,cmd.key) and state.key.EventID == '' and state.token == '' then
    if not valid_exit() then return -2 end
    if state.phase == 'stopped' then
      redis.call('SET',KEYS[1],stop_receipt(false,true,state.stop_persisted,state.source_completed),'PX',cmd.ttl)
      if stop_ready(state,true,state.stop_persisted) then release_matching(state.key) end
      return 1
    elseif state.phase == 'failed' and state.exit_recorded == true then
      local result = cmd.retained
      if state.source_completed == true or cmd.completed == true then result = cmd.retainedCompleted end
      redis.call('SET',KEYS[1],result,'PX',cmd.ttl)
      return 1
    end
    return -2
  end
  if (raw or '') ~= cmd.previous then return -2 end
  if state and state.phase ~= 'complete' and not stop_ready(state,state.exit_recorded,state.stop_persisted) then
    return 0
  end
  if marker and not source_marker(cmd.key) then return 0 end
  local awaiting = queue_awaiting(KEYS[4])
  if awaiting == nil then return -1 end
  if not awaiting then return 0 end
  local result = cmd.retained
  if cmd.completed == true then result = cmd.retainedCompleted end
  redis.call('SET',KEYS[1],result,'PX',cmd.ttl)
  return 1
end
if mode == 'confirm_source_complete' then
  if not same_receipt() or not valid_exit() or state.exit_recorded ~= true
      or state.key.EventID ~= '' or state.token ~= '' then return -2 end
  if state.source_completed == true then return 1 end
  if state.phase ~= 'failed' then return 0 end
  redis.call('SET',KEYS[1],cmd.retainedCompleted,'PX',cmd.ttl)
  return 1
end
if mode == 'confirm_stop' or mode == 'finish_source' then
  if not same_receipt() or not valid_exit() then return -2 end
  if state.phase == 'complete' and mode == 'confirm_stop' then return 1 end
  if state.phase ~= 'stopped' then return 0 end
  local exited,persisted = state.exit_recorded == true,state.stop_persisted == true
  if mode == 'finish_source' then
    if state.token ~= nil and state.token ~= '' or state.key.EventID ~= nil and state.key.EventID ~= '' then
      return -2
    end
    exited = true
  else persisted = true end
  redis.call('SET',KEYS[1],stop_receipt(state.issued,exited,persisted,state.source_completed),'PX',cmd.ttl)
  if stop_ready(state,exited,persisted) then release_matching(state.key) end
  return 1
end
if mode == 'finish' then
  if not same_receipt() or not valid_exit() then return -2 end
  local result = nil
  if state.phase == 'stopped' then
    result = stop_receipt(state.issued,true,state.stop_persisted,state.source_completed)
    if stop_ready(state,true,state.stop_persisted) then release_matching(state.key) end
  elseif state.phase == 'complete' then
    local awaiting = queue_awaiting(KEYS[6])
    if awaiting == nil then
      redis.call('SET',KEYS[1],cmd.completeExited,'PX',cmd.ttl)
      return -1
    end
    if not awaiting then release_matching(state.key) end
    result = cmd.completeExited
  elseif state.phase == 'prepared' or state.phase == 'issued' or state.phase == 'failed' then
    if cmd.success then
      if not state.issued or not exact(KEYS[4],cmd.expected) then
        local failed = cmd.failedUnissued
        if state.issued then failed = cmd.failedIssued end
        redis.call('SET',KEYS[1],failed,'PX',cmd.ttl)
        return -2
      end
      local awaiting = queue_awaiting(KEYS[6])
      if awaiting == nil then
        redis.call('SET',KEYS[1],cmd.failedIssued,'PX',cmd.ttl)
        return -1
      end
      for i,v in ipairs(cmd.source) do redis.call('LSET',KEYS[4],i-1,v) end
      if not awaiting then release_matching(state.key) end
      result = cmd.completeExited
    elseif state.issued then result = cmd.failedIssued else result = cmd.failedUnissued end
  else return -1 end
  redis.call('SET',KEYS[1],result,'PX',cmd.ttl)
  return 1
end
if mode ~= 'stop' and (raw or '') ~= cmd.previous then return -2 end
if mode == 'confirm' then
  if not state or state.phase ~= 'issued' or not state.issued or state.token ~= cmd.token then return 0 end
  if not marker or marker.assistant_message_id ~= cmd.target or marker.request_id ~= cmd.targetRun then return 0 end
  local s,t = stopped(KEYS[3]), stopped(KEYS[5])
  if s == nil or t == nil then return -1 end
  if s or t then return 0 end
  return 1
end
if mode == 'start' then
  if not state or state.phase ~= 'prepared' or state.token ~= cmd.token then return 0 end
  if not source_marker(state.key) then return 0 end
  local s,t = stopped(KEYS[3]), stopped(KEYS[5])
  if s == nil or t == nil then return -1 end
  if s or t then return 0 end
  if not exact(KEYS[4],cmd.expected) or redis.call('LLEN',KEYS[6]) ~= 0 then return -2 end
  for i,v in ipairs(cmd.source) do redis.call('LSET',KEYS[4],i-1,v) end
  for _,v in ipairs(cmd.destination) do redis.call('RPUSH',KEYS[6],v) end
  redis.call('PEXPIRE',KEYS[4],cmd.ttl)
  redis.call('PEXPIRE',KEYS[6],cmd.ttl)
  redis.call('SET',KEYS[2],cmd.marker,'PX',cmd.ttl)
elseif mode == 'stop' then
  if cmd.replace then
    if (raw or '') ~= cmd.previous then return -2 end
    if not state or state.phase ~= 'complete' and state.phase ~= 'stopped' then return -2 end
    if state.phase == 'stopped' and not stop_ready(state,state.exit_recorded,state.stop_persisted) then return 0 end
    if not source_marker(cmd.key) then return 0 end
    state = nil
  end
  if state then
    if not same_receipt() or not valid_exit() then return -2 end
    if state.phase == 'complete' then return 1 end
    local conflict = marker and ((marker.assistant_message_id == state.key.SourceMessage
      and marker.request_id ~= state.key.SourceRun) or (marker.assistant_message_id == cmd.target
      and marker.request_id ~= cmd.targetRun))
    if conflict then
      if stop_ready(state,state.exit_recorded,state.stop_persisted) then return 1 end
      return -2
    end
  elseif (raw or '') ~= cmd.previous and not cmd.replace then return -2 end
  if not state and (not source_marker(cmd.key) or redis.call('LLEN',KEYS[4]) == 0) then return 0 end
  if not exact(KEYS[4],cmd.expected) and not exact(KEYS[4],cmd.completedExpected) then return -2 end
  if not exact(KEYS[6],cmd.targetExpected) then return -2 end
  for i,v in ipairs(cmd.source) do redis.call('LSET',KEYS[4],i-1,v) end
  for i,v in ipairs(cmd.destination) do redis.call('LSET',KEYS[6],i-1,v) end
  if not state or state.source_completed ~= true then
    redis.call('RPUSH',KEYS[3],cmd.stop)
    redis.call('PEXPIRE',KEYS[3],cmd.ttl)
  end
  if cmd.hasTarget then
    redis.call('RPUSH',KEYS[5],cmd.stop)
    redis.call('PEXPIRE',KEYS[5],cmd.ttl)
  end
  local issued = state and state.issued == true
  local exited = state and state.exit_recorded == true
  local persisted = state and state.phase == 'stopped' and state.stop_persisted == true
  local completed = state and state.source_completed == true
  redis.call('SET',KEYS[1],stop_receipt(issued,exited,persisted,completed),'PX',cmd.ttl)
  if state and stop_ready(state,exited,persisted) then release_matching(state.key) end
  return 1
else return -1 end
redis.call('SET',KEYS[1],cmd.state,'PX',cmd.ttl)
return 1
`)

func (r *RedisStreamManager) pendingAction(ctx context.Context, key interfaces.PendingInputKey,
	mode string, cmd map[string]any,
) (bool, error) {
	_, target, run := key.IDs()
	cmd["target"], cmd["targetRun"] = target, run
	cmd["ttl"] = r.ttl.Milliseconds()
	raw, err := json.Marshal(cmd)
	if err != nil {
		return false, errPendingHandoff
	}
	result, err := pendingLifecycleCAS.Run(ctx, r.client, []string{
		r.pendingStateKey(key.SessionID), r.buildLiveRunKey(key.SessionID),
		r.buildKey(key.SessionID, key.SourceMessage), r.buildSteerKey(key.SessionID, key.SourceMessage),
		r.buildKey(key.SessionID, target), r.buildSteerKey(key.SessionID, target),
	}, mode, string(raw)).Int()
	if err != nil {
		return false, err
	}
	if result < 0 {
		return false, errPendingHandoff
	}
	return result == 1, nil
}

func encodedPendingState(state *pendingLifecycleReceipt) string {
	return encodedExitReceipt(state, state.Phase, state.Issued, state.ExitRecorded)
}

// PreparePendingInput preserves the exact authorized raw snapshot comparison.
func (r *RedisStreamManager) PreparePendingInput(ctx context.Context, key interfaces.PendingInputKey, token string,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	state, raw, err := preparedState(key, token, snapshot, backlog)
	if err != nil {
		return false, err
	}
	previous, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	expected := ""
	if previous != nil {
		expected = previous.StorageRaw
		state.SourceCompleted = pendingCompletedSource(previous, key)
	}
	return r.pendingAction(ctx, key, "prepare", map[string]any{
		"key": key, "previous": expected, "expected": raw, "state": encodedPendingState(state),
	})
}

// StartPendingInput issues at most once and never infers success from an error.
func (r *RedisStreamManager) StartPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token || state.Phase != "prepared" {
		return false, nil
	}
	raw, err := r.client.LRange(ctx, r.buildSteerKey(key.SessionID, key.SourceMessage), 0, -1).Result()
	if err != nil {
		return false, err
	}
	source, dest, err := pendingStartPayload(state, raw)
	if err != nil {
		return false, err
	}
	previous := state.StorageRaw
	state.Phase, state.Issued = "issued", true
	_, target, run := key.IDs()
	marker, err := r.marshalLiveRun(target, run)
	if err != nil {
		return false, err
	}
	return r.pendingAction(ctx, key, "start", map[string]any{
		"previous": previous, "token": token, "expected": raw,
		"source": source, "destination": dest, "state": encodedPendingState(state), "marker": string(marker),
	})
}

func stoppedExitVariants(state *pendingLifecycleReceipt) map[string]any {
	cmd := map[string]any{"receiptDigest": state.Digest, "receiptSelected": state.Selected}
	for bits := 0; bits < 16; bits++ {
		detached := *state
		detached.StopPersisted = bits&1 != 0
		detached.SourceCompleted = bits&8 != 0
		cmd["stopped"+strconv.Itoa(bits)] = encodedExitReceipt(&detached, "stopped", bits&4 != 0, bits&2 != 0)
	}
	return cmd
}

// FinishPendingInput records trusted invocation exit on the exact receipt.
// Only outcome/exit facts commute with Stop; receipt identity never does.
func (r *RedisStreamManager) FinishPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	token string, success bool,
) error {
	if !key.Valid() || token == "" {
		return errPendingHandoff
	}
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return err
	}
	if state == nil || state.Key != key || state.Token != token {
		return errPendingHandoff
	}
	cmd := stoppedExitVariants(state)
	cmd["key"], cmd["token"], cmd["success"] = key, token, success
	cmd["failedIssued"] = encodedExitReceipt(state, "failed", true, true)
	cmd["failedUnissued"] = encodedExitReceipt(state, "failed", false, true)
	cmd["completeExited"] = encodedExitReceipt(state, "complete", true, true)
	recordUnacknowledgedExit := func(cause error) error {
		cmd["success"] = false
		_, recordErr := r.pendingAction(ctx, key, "finish", cmd)
		return errors.Join(cause, recordErr)
	}
	raw, source := []string{}, []string{}
	if success && state.Phase != "stopped" && state.Phase != "complete" {
		raw, err = r.client.LRange(ctx, r.buildSteerKey(key.SessionID, key.SourceMessage), 0, -1).Result()
		if err != nil {
			return recordUnacknowledgedExit(err)
		}
		source = slices.Clone(raw)
		found := false
		for i, item := range raw {
			row, e := strictSteerRecord([]byte(item))
			if e != nil {
				return recordUnacknowledgedExit(e)
			}
			if row.ID == key.EventID {
				source[i], err = markPendingTransfer(item, key.SourceRun, false)
				if err != nil {
					return recordUnacknowledgedExit(err)
				}
				found = true
			}
		}
		if !found {
			return recordUnacknowledgedExit(errPendingHandoff)
		}
	}
	cmd["expected"], cmd["source"] = raw, source
	_, err = r.pendingAction(ctx, key, "finish", cmd)
	return err
}

// ConfirmPendingInputStartup uses the same backend gate, without changing
// stored protocol, TTL or queue delivery. Unknown reads never grant entry.
func (r *RedisStreamManager) ConfirmPendingInputStartup(ctx context.Context, key interfaces.PendingInputKey,
	token string,
) (bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return false, err
	}
	if state == nil || state.Key != key || state.Token != token || state.Phase != "issued" || !state.Issued {
		return false, nil
	}
	return r.pendingAction(ctx, key, "confirm", map[string]any{"previous": state.StorageRaw, "token": token})
}

// StopPendingInput atomically fences issuance and locates the possible target.
func (r *RedisStreamManager) StopPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	stop interfaces.StreamEvent,
) (*interfaces.PendingInputState, bool, error) {
	state, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return nil, false, err
	}
	previous := ""
	hasTarget := false
	replace := false
	if state != nil {
		previous = state.StorageRaw
		_, target, run := state.Key.IDs()
		if state.Key.TenantID != key.TenantID || state.Key.OwnerID != key.OwnerID ||
			!samePendingSource(state.Key, key) && (key.SourceMessage != target || key.SourceRun != run) {
			if state.Key.TenantID != key.TenantID || state.Key.OwnerID != key.OwnerID ||
				state.Phase != "complete" && state.Phase != "stopped" {
				return nil, false, nil
			}
			if state.Phase == "stopped" && !pendingStopReady(state) {
				return nil, false, nil
			}
			state, replace = nil, true
		}
		if state != nil {
			hasTarget = state.Key.Valid()
			key = state.Key
		}
	}
	if state == nil {
		state = &pendingLifecycleReceipt{PendingInputState: interfaces.PendingInputState{Key: key}}
	}
	source, err := r.client.LRange(ctx, r.buildSteerKey(key.SessionID, key.SourceMessage), 0, -1).Result()
	if err != nil {
		return nil, false, err
	}
	_, target, _ := key.IDs()
	dest := []string{}
	if hasTarget {
		dest, err = r.client.LRange(ctx, r.buildSteerKey(key.SessionID, target), 0, -1).Result()
		if err != nil {
			return nil, false, err
		}
	}
	state.Phase = "stopped"
	eventRaw, err := json.Marshal(stop)
	if err != nil {
		return nil, false, err
	}
	completedExpected := slices.Clone(source)
	for i, item := range source {
		row, parseErr := strictSteerRecord([]byte(item))
		if parseErr == nil && row.ID == key.EventID {
			completedExpected[i], err = markPendingTransfer(item, key.SourceRun, false)
			if err != nil {
				return nil, false, err
			}
		}
	}
	cmd := stoppedExitVariants(state)
	cmd["previous"], cmd["key"], cmd["replace"], cmd["token"] = previous, key, replace, state.Token
	cmd["expected"], cmd["completedExpected"] = source, completedExpected
	cmd["source"] = pendingStopPayload(source, key.SourceRun)
	cmd["destination"] = pendingStopPayload(dest, key.SourceRun)
	cmd["targetExpected"], cmd["hasTarget"], cmd["stop"] = dest, hasTarget, string(eventRaw)
	won, err := r.pendingAction(ctx, key, "stop", cmd)
	if err != nil || !won {
		return nil, won, err
	}
	// The script may have merged a concurrent Finish. Return the actual
	// committed receipt; a lost read remains unknown and never releases more.
	current, err := r.lookupPendingReceipt(ctx, key.SessionID)
	if err != nil {
		return nil, false, err
	}
	if current == nil || current.Key != key || current.Token != state.Token {
		return nil, false, errPendingHandoff
	}
	return copyPendingState(current), true, nil
}
