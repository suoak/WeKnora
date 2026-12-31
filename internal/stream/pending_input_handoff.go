package stream

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/redis/go-redis/v9"
)

var errPendingHandoff = errors.New("pending-input handoff could not be verified")

// Build detached complete replacements before any storage mutation. The first
// destination record is reserved, not a second instruction for the new engine.
// A lost commit acknowledgement leaves that record for reconciliation, never an
// automatic second model invocation or a random replacement request ID.
func pendingTransfer(key interfaces.PendingInputKey, snapshot, backlog []interfaces.StreamEvent) (
	[]string, []string, []string, error,
) {
	if !key.Valid() || len(backlog) == 0 || backlog[0].ID != key.EventID {
		return nil, nil, nil, errPendingHandoff
	}
	selected := make(map[string]int, len(backlog))
	for i, row := range backlog {
		if _, exists := selected[row.ID]; exists || row.ID == "" {
			return nil, nil, nil, errPendingHandoff
		}
		selected[row.ID] = i
	}
	_, _, request := key.IDs()
	original, source := make([]string, 0, len(snapshot)), make([]string, 0, len(snapshot))
	destination := make([]string, len(backlog))
	seen := make(map[string]bool, len(snapshot))
	for _, row := range snapshot {
		raw := row.SteerSnapshotRaw
		detached, err := strictSteerRecord([]byte(raw))
		if err != nil || seen[row.ID] {
			return nil, nil, nil, errPendingHandoff
		}
		// Compare decoded views only to bind the inspected event to the stored
		// bytes. The storage comparison itself uses the exact original record.
		decodedView, err := json.Marshal(detached)
		if err != nil {
			return nil, nil, nil, errPendingHandoff
		}
		view, err := json.Marshal(row)
		if err != nil || string(view) != string(decodedView) {
			return nil, nil, nil, errPendingHandoff
		}
		delivery, validDelivery := detached.Data["delivery"].(string)
		_, hasConsumed := detached.Data["consumed"]
		consumed, validConsumed := detached.Data["consumed"].(bool)
		if !validDelivery || delivery != "inject" && delivery != "after" ||
			hasConsumed && !validConsumed || strings.TrimSpace(detached.Content) == "" {
			return nil, nil, nil, errPendingHandoff
		}
		seen[row.ID] = true
		original = append(original, raw)
		if index, ok := selected[row.ID]; ok {
			wanted := backlog[index]
			wantedView, err := json.Marshal(wanted)
			if err != nil || wanted.SteerSnapshotRaw != raw || string(wantedView) != string(view) || consumed {
				return nil, nil, nil, errPendingHandoff
			}
			consumedRecord, err := markPendingTransfer(raw, request, false)
			if err != nil {
				return nil, nil, nil, err
			}
			source = append(source, consumedRecord)
			destination[index] = raw
			if index == 0 {
				destination[index], err = markPendingTransfer(raw, request, true)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			delete(selected, row.ID)
		} else {
			source = append(source, raw)
		}
	}
	if len(selected) != 0 {
		return nil, nil, nil, errPendingHandoff
	}
	return original, source, destination, nil
}

// Change only delivery metadata, leaving the original nested payload intact.
func markPendingTransfer(raw, request string, first bool) (string, error) {
	var record map[string]json.RawMessage
	var data map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &record) != nil || json.Unmarshal(record["data"], &data) != nil || data == nil {
		return "", errPendingHandoff
	}
	encodedRequest, err := json.Marshal(request)
	if err != nil {
		return "", errPendingHandoff
	}
	data["consumed"], data["pending_handoff"] = json.RawMessage("true"), encodedRequest
	if first {
		data["pending_handoff_first"] = json.RawMessage("true")
	}
	record["data"], err = json.Marshal(data)
	if err != nil {
		return "", errPendingHandoff
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return "", errPendingHandoff
	}
	return string(encoded), nil
}

// ClaimPendingInput compares and transfers the source under the existing locks.
func (m *MemoryStreamManager) ClaimPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	original, source, destination, err := pendingTransfer(key, snapshot, backlog)
	if err != nil {
		return false, err
	}
	_, assistant, request := key.IDs()
	m.mu.Lock()
	defer m.mu.Unlock()
	marker := m.liveRuns[key.SessionID]
	if marker.assistantMessageID != key.SourceMessage || marker.requestID != key.SourceRun {
		return false, nil
	}
	session := m.streams[key.SessionID]
	old := session[key.SourceMessage]
	if old == nil || session[assistant] != nil {
		return false, nil
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, row := range old.events {
		raw, err := json.Marshal(row)
		if err != nil {
			return false, errPendingHandoff
		}
		var detached interfaces.StreamEvent
		if json.Unmarshal(raw, &detached) != nil || detached.Type == "" {
			return false, errPendingHandoff
		}
		if row.Type == types.ResponseType("stop") {
			return false, nil
		}
	}
	current := make([]string, 0, len(old.steerEvents))
	for _, row := range old.steerEvents {
		raw, err := json.Marshal(row)
		if err != nil {
			return false, errPendingHandoff
		}
		current = append(current, string(raw))
	}
	if !slices.Equal(original, current) {
		return false, nil
	}
	updated, moved := make([]interfaces.StreamEvent, len(source)), make([]interfaces.StreamEvent, len(destination))
	for i, raw := range source {
		updated[i], err = strictSteerRecord([]byte(raw))
		if err != nil {
			return false, err
		}
	}
	for i, raw := range destination {
		moved[i], err = strictSteerRecord([]byte(raw))
		if err != nil {
			return false, err
		}
	}
	old.steerEvents, old.lastUpdated = updated, time.Now()
	session[assistant] = &memoryStreamData{steerEvents: moved, lastUpdated: time.Now()}
	m.liveRuns[key.SessionID] = liveRunMarker{assistantMessageID: assistant, requestID: request}
	return true, nil
}

// Every possible decode/type failure precedes the first mutation. No separate
// consume flag update or late sweep can resend the reserved first instruction.
var pendingHandoffCAS = redis.NewScript(`
local marker = redis.call('GET', KEYS[1])
if not marker then return 0 end
local ok, live = pcall(cjson.decode, marker)
if not ok or type(live) ~= 'table' then return -1 end
if live.assistant_message_id ~= ARGV[1] or live.request_id ~= ARGV[2] then return 0 end
if redis.call('EXISTS', KEYS[4]) ~= 0 then return 0 end
local events = redis.call('LRANGE', KEYS[3], 0, -1)
for _, raw in ipairs(events) do
  local valid, row = pcall(cjson.decode, raw)
  if not valid or type(row) ~= 'table' or type(row.type) ~= 'string' or row.type == '' then return -1 end
  if row.type == 'stop' then return 0 end
end
local expected = cjson.decode(ARGV[3])
local source = cjson.decode(ARGV[4])
local destination = cjson.decode(ARGV[5])
local current = redis.call('LRANGE', KEYS[2], 0, -1)
if #current ~= #expected then return 0 end
for i, raw in ipairs(current) do if raw ~= expected[i] then return 0 end end
for i, raw in ipairs(source) do redis.call('LSET', KEYS[2], i - 1, raw) end
for _, raw in ipairs(destination) do redis.call('RPUSH', KEYS[4], raw) end
redis.call('PEXPIRE', KEYS[2], ARGV[7])
redis.call('PEXPIRE', KEYS[4], ARGV[7])
redis.call('SET', KEYS[1], ARGV[6], 'PX', ARGV[7])
return 1
`)

// ClaimPendingInput uses one atomic comparison, never the overwrite claim API.
func (r *RedisStreamManager) ClaimPendingInput(ctx context.Context, key interfaces.PendingInputKey,
	snapshot, backlog []interfaces.StreamEvent,
) (bool, error) {
	original, source, destination, err := pendingTransfer(key, snapshot, backlog)
	if err != nil {
		return false, err
	}
	_, assistant, request := key.IDs()
	marker, err := r.marshalLiveRun(assistant, request)
	if err != nil {
		return false, err
	}
	encode := func(rows []string) string { raw, _ := json.Marshal(rows); return string(raw) }
	result, err := pendingHandoffCAS.Run(ctx, r.client, []string{
		r.buildLiveRunKey(key.SessionID), r.buildSteerKey(key.SessionID, key.SourceMessage),
		r.buildKey(key.SessionID, key.SourceMessage), r.buildSteerKey(key.SessionID, assistant),
	}, key.SourceMessage, key.SourceRun, encode(original), encode(source), encode(destination),
		string(marker), r.ttl.Milliseconds()).Int()
	if err != nil {
		return false, err // Unknown commit: do not overwrite, roll back, retry or start.
	}
	if result < 0 {
		return false, errPendingHandoff
	}
	return result == 1, nil
}

func pendingStopRecords(raw []string) (bool, error) {
	stopped := false
	for _, record := range raw {
		var row interfaces.StreamEvent
		if json.Unmarshal([]byte(record), &row) != nil || row.Type == "" {
			return false, errPendingHandoff
		}
		stopped = stopped || row.Type == types.ResponseType("stop")
	}
	return stopped, nil
}

// PendingInputStopped refuses corrupt or unreadable stop history. It never
// changes delivery offsets, marker ownership or retention times.
func (r *RedisStreamManager) PendingInputStopped(ctx context.Context, session, message string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	raw, err := r.client.LRange(ctx, r.buildKey(session, message), 0, -1).Result()
	if err != nil {
		return false, err
	}
	return pendingStopRecords(raw)
}

// PendingInputStopped is the detached Memory counterpart of the strict Redis read.
func (m *MemoryStreamManager) PendingInputStopped(ctx context.Context, session, message string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	rows, _, err := m.GetEvents(ctx, session, message, 0)
	if err != nil {
		return false, err
	}
	raw := make([]string, 0, len(rows))
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			return false, errPendingHandoff
		}
		raw = append(raw, string(encoded))
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return pendingStopRecords(raw)
}

// ReleasePendingInputSource cannot clear a marker rebound to another request,
// even when its assistant ID is the same. Unknown destinations are untouched.
func (m *MemoryStreamManager) ReleasePendingInputSource(ctx context.Context, session, message, request string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	marker := m.liveRuns[session]
	if pendingStopBlocksRelease(m.pendingInputs[session], message, request) {
		return nil
	}
	if request != "" && marker.assistantMessageID == message && marker.requestID == request {
		delete(m.liveRuns, session)
	}
	return nil
}

var pendingSourceReleaseCAS = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw then return 0 end
local ok, live = pcall(cjson.decode, raw)
if not ok or type(live) ~= 'table' then return -1 end
if live.assistant_message_id ~= ARGV[1] or live.request_id ~= ARGV[2] then return 0 end
if (redis.call('GET',KEYS[2]) or '') ~= ARGV[3] then return -1 end
if ARGV[4] == 'blocked' then return 0 end
return redis.call('DEL', KEYS[1])
`)

// ReleasePendingInputSource is the Redis counterpart of the two-ID comparison.
func (r *RedisStreamManager) ReleasePendingInputSource(ctx context.Context, session, message, request string) error {
	if message == "" || request == "" {
		return errPendingHandoff
	}
	state, err := r.lookupPendingReceipt(ctx, session)
	if err != nil {
		return err
	}
	raw, decision := "", "release"
	if state != nil {
		raw = state.StorageRaw
		if pendingStopBlocksRelease(state, message, request) {
			decision = "blocked"
		}
	}
	result, err := pendingSourceReleaseCAS.Run(ctx, r.client,
		[]string{r.buildLiveRunKey(session), r.pendingStateKey(session)}, message, request, raw, decision).Int()
	if err != nil {
		return err
	}
	if result < 0 {
		return errPendingHandoff
	}
	return nil
}
