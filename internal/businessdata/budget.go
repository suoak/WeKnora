package businessdata

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"
)

// Total attempt deadline rules from 10-G: the deadline starts at the business
// attempt and is never reset per phase. Before dispatching SQL, when less
// than 200ms remain, the caller must return TIMED_OUT without any query;
// otherwise the server timeout is floor(remaining_ms) clamped to [1, 5000]
// and must never be 0 (MySQL treats 0 as unlimited).
const (
	MinRemainingToStart = 200 * time.Millisecond
	MaxServerTimeoutMS  = 5000
	MaxWriteDeadline    = time.Second
	// MaxAttemptTotal is the hard ceiling on one attempt's total budget,
	// regardless of how AttemptBudget was constructed or mutated.
	MaxAttemptTotal = 5 * time.Second
)

// NowFunc returns the current time. Production callers use time.Now; tests
// may inject a deterministic clock.
type NowFunc func() time.Time

// AttemptBudget is the shared total deadline of one business attempt. Its
// fields are exported for value construction/compatibility, but every method
// enforces the hard 5-second ceiling: a struct literal or post-construction
// mutation can only tighten, never expand, the budget.
type AttemptBudget struct {
	StartedAt time.Time
	Total     time.Duration
}

// NewAttemptBudget builds an attempt budget starting at now with the given
// timeout in seconds (clamped to the supported 1..5 second policy range;
// non-positive values use the default 5 seconds).
func NewAttemptBudget(now time.Time, timeoutSeconds int) AttemptBudget {
	if timeoutSeconds <= 0 {
		timeoutSeconds = DefaultQueryTimeoutSeconds
	}
	if timeoutSeconds < MinPolicyQueryTimeoutSeconds {
		timeoutSeconds = MinPolicyQueryTimeoutSeconds
	}
	if timeoutSeconds > MaxPolicyQueryTimeoutSeconds {
		timeoutSeconds = MaxPolicyQueryTimeoutSeconds
	}
	return AttemptBudget{
		StartedAt: now,
		Total:     time.Duration(timeoutSeconds) * time.Second,
	}
}

// effectiveTotal clamps the configured total to (0, MaxAttemptTotal].
func (b AttemptBudget) effectiveTotal() time.Duration {
	total := b.Total
	if total > MaxAttemptTotal {
		total = MaxAttemptTotal
	}
	if total <= 0 {
		return 0
	}
	return total
}

// Deadline returns the absolute end of the attempt. A zero effective total
// or zero StartAt yields a zero deadline, which Remaining treats as expired.
func (b AttemptBudget) Deadline() time.Time {
	total := b.effectiveTotal()
	if total <= 0 || b.StartedAt.IsZero() {
		return time.Time{}
	}
	return b.StartedAt.Add(total)
}

// Remaining returns the time left before the total deadline at now. A
// non-positive result means the attempt is expired.
func (b AttemptBudget) Remaining(now time.Time) time.Duration {
	deadline := b.Deadline()
	if deadline.IsZero() {
		return 0
	}
	return deadline.Sub(now)
}

// CheckContext reports CANCELED when ctx is canceled, TIMED_OUT when the
// context deadline or the shared attempt deadline has passed, and nil when
// work may continue. It never mutates the budget.
func (b AttemptBudget) CheckContext(ctx context.Context, now time.Time) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return codeError(CodeTimedOut)
			}
			return codeError(CodeCanceled)
		}
	}
	if b.Remaining(now) <= 0 {
		return codeError(CodeTimedOut)
	}
	return nil
}

// ServerTimeoutMillis computes the MySQL MAX_EXECUTION_TIME value in whole
// milliseconds from the remaining attempt budget:
//   - remaining < 200ms: TIMED_OUT (caller dispatches zero SQL)
//   - otherwise floor(remaining/ms) clamped to [1, 5000]
//   - a non-positive result is a programming refusal, never MySQL 0.
func (b AttemptBudget) ServerTimeoutMillis(now time.Time) (int, error) {
	remaining := b.Remaining(now)
	if remaining < MinRemainingToStart {
		return 0, codeError(CodeTimedOut)
	}
	ms := int(remaining / time.Millisecond)
	if ms > MaxServerTimeoutMS {
		ms = MaxServerTimeoutMS
	}
	if ms < 1 {
		return 0, codeError(CodeTimedOut)
	}
	return ms, nil
}

// WriteDeadline returns min(total attempt deadline, now+1s, key/grant expiry)
// for the final single write of frozen RPC bytes. Expiry values that are zero
// are ignored. The total deadline is clamped to the hard attempt ceiling.
func (b AttemptBudget) WriteDeadline(now, keyExpiry, grantExpiry time.Time) time.Time {
	deadline := now.Add(MaxWriteDeadline)
	total := b.Deadline()
	if !total.IsZero() && total.Before(deadline) {
		deadline = total
	}
	if !keyExpiry.IsZero() && keyExpiry.Before(deadline) {
		deadline = keyExpiry
	}
	if !grantExpiry.IsZero() && grantExpiry.Before(deadline) {
		deadline = grantExpiry
	}
	return deadline
}

// RowSource is the minimal pull interface a trusted executor adapts from a
// bounded SQL cursor. This package ships no database driver or network
// client; tests use purely in-memory sources. Next must not block
// indefinitely: callers check the shared deadline between rows.
type RowSource interface {
	Next() bool
	Row() Row
	Err() error
	Close() error
}

// Scan buffer limits. A row value and the cumulative bound rows are capped
// so scanning can never accumulate more text/encoded bytes than the final
// RPC budget could carry. Envelope metadata is reserved conservatively.
const (
	MaxScanValueBytes   = MaxRPCBytes
	scanEnvelopeReserve = 4096
	ScanBufferLimit     = MaxRPCBytes - scanEnvelopeReserve
)

// detachRow validates and deep-copies one source row so later Next/Close
// calls (or cursor buffer reuse) cannot mutate buffered data. Only the
// scalar types the encoder accepts are allowed; []byte values are copied
// before the next Next call. It returns the detached row and its encoded
// JSON size estimate.
func detachRow(row Row, columns []CompiledColumn) (Row, int, error) {
	if len(row) != len(columns) {
		return nil, 0, codeError(CodeOutputEncodingError)
	}
	out := make(Row, len(row))
	encodedSize := 2 // []
	for i, v := range row {
		switch x := v.(type) {
		case nil:
			out[i] = nil
			encodedSize += 4
		case string:
			if len(x) > MaxScanValueBytes {
				return nil, 0, codeError(CodeQueryBudgetExceeded)
			}
			out[i] = string([]byte(x))
			encodedSize += exactOrWorstJSONStringSize(x) + 1
		case []byte:
			if len(x) > MaxScanValueBytes {
				return nil, 0, codeError(CodeQueryBudgetExceeded)
			}
			copied := make([]byte, len(x))
			copy(copied, x)
			out[i] = copied
			encodedSize += exactOrWorstJSONStringSize(string(copied)) + 1
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, bool:
			out[i] = x
			encodedSize += 24
		default:
			return nil, 0, codeError(CodeOutputEncodingError)
		}
	}
	return out, encodedSize, nil
}

// ScanRows consumes at most limit+1 rows from src into memory under the
// shared deadline and context and a cumulative byte bound (ScanBufferLimit).
// It returns:
//   - up to limit rows in QueryResult.Rows (deep-detached copies; []byte
//     values are copied before the next source pull)
//   - QueryResult.ObservedRows = actual rows consumed, including an extra
//     row read only to determine has_more
//   - QueryResult.HasMore = true when an extra row was observed or the byte
//     bound stopped buffering
//   - QueryResult.Truncated / TruncationReason when a row could not be
//     buffered within the byte bound
//
// On any context cancellation, shared-deadline expiry, row width mismatch,
// invalid value type or source error, all buffered rows are discarded and a
// fixed code is returned. No row buffer is logged, stored or returned
// partially in those cases.
func ScanRows(
	ctx context.Context,
	budget AttemptBudget,
	now NowFunc,
	src RowSource,
	columns []CompiledColumn,
	limit int,
	maxRows int,
) (QueryResult, error) {
	if now == nil {
		now = time.Now
	}
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	if maxRows > DefaultMaxRows {
		maxRows = DefaultMaxRows
	}
	if limit < 1 {
		return QueryResult{}, codeError(CodeInvalidArguments)
	}
	if limit > maxRows {
		limit = maxRows
	}
	if len(columns) > DefaultQueryLimits().MaxSelect+DefaultQueryLimits().MaxAggregates {
		return QueryResult{}, codeError(CodeInvalidArguments)
	}
	if src == nil {
		return QueryResult{}, codeError(CodeSourceUnavailable)
	}
	if err := budget.CheckContext(ctx, now()); err != nil {
		_ = src.Close()
		return QueryResult{}, err
	}
	result := QueryResult{
		Columns: append([]CompiledColumn(nil), columns...),
		Rows:    make([]Row, 0, limit),
	}
	observed := 0
	bufferedBytes := 0
	discard := func(err error) (QueryResult, error) {
		result.Rows = nil
		result.ObservedRows = 0
		result.HasMore = false
		result.Truncated = false
		result.TruncationReason = ""
		_ = src.Close()
		return QueryResult{}, err
	}
	for observed < limit+1 {
		// Check the shared deadline/context before pulling each row so a
		// canceled request never buffers more data.
		if err := budget.CheckContext(ctx, now()); err != nil {
			return discard(err)
		}
		if !src.Next() {
			break
		}
		observed++
		row := src.Row()
		detached, size, err := detachRow(row, columns)
		if err != nil {
			if CodeOf(err) == CodeQueryBudgetExceeded {
				// This row cannot fit the scan buffer: discard it, stop
				// reading, and report truncation without buffering it.
				result.Truncated = true
				result.TruncationReason = "byte_limit"
				result.HasMore = true
				break
			}
			return discard(err)
		}
		if observed > limit {
			// Extra row only determines has_more; it is not buffered.
			result.HasMore = true
			continue
		}
		if bufferedBytes+size > ScanBufferLimit {
			result.Truncated = true
			result.TruncationReason = "byte_limit"
			result.HasMore = true
			break
		}
		bufferedBytes += size
		result.Rows = append(result.Rows, detached)
	}
	if result.Truncated {
		// Do not trust src.Err after a deliberate byte-bound stop unless a
		// source error is reported; still close the source.
		if err := src.Err(); err != nil {
			return discard(codeError(CodeSourceUnavailable))
		}
		if err := budget.CheckContext(ctx, now()); err != nil {
			return discard(err)
		}
		if err := src.Close(); err != nil {
			return discard(codeError(CodeSourceUnavailable))
		}
		result.ObservedRows = observed
		return result, nil
	}
	if err := src.Err(); err != nil {
		return discard(codeError(CodeSourceUnavailable))
	}
	// The deadline may have expired while the last row was being read.
	if err := budget.CheckContext(ctx, now()); err != nil {
		return discard(err)
	}
	if err := src.Close(); err != nil {
		return discard(codeError(CodeSourceUnavailable))
	}
	result.ObservedRows = observed
	return result, nil
}

// KeysetCursor returns the stable-key values of the last buffered row in
// stable-sort-key column order, for a trusted caller building the next
// controlled page request. It returns nil when the table has no verified
// keyset key, no rows were buffered, or the last row lacks the key columns.
// Values are copies; the raw RPC payload is never changed by this helper.
func KeysetCursor(table Table, columns []CompiledColumn, result QueryResult) []any {
	key, ok := table.KeysetKey()
	if !ok || len(result.Rows) == 0 {
		return nil
	}
	columnIndex := make(map[string]int, len(columns))
	for i, col := range columns {
		columnIndex[col.FieldID] = i
	}
	last := result.Rows[len(result.Rows)-1]
	cursor := make([]any, 0, len(key))
	for _, f := range key {
		idx, ok := columnIndex[f.FieldID]
		if !ok || idx >= len(last) {
			return nil
		}
		cursor = append(cursor, last[idx])
	}
	return cursor
}

// encodedJSONStringSize returns a conservative upper bound on the UTF-8
// byte length of the JSON string literal for n raw bytes (every byte may
// escape to at most 6 bytes, enclosing quotes add 2).
func encodedJSONStringSize(n int) int {
	return n*6 + 2
}

// exactOrWorstJSONStringSize returns the exact escaped JSON string size for
// valid UTF-8, or the worst-case n*6+2 bound for invalid UTF-8 (the encoder
// rejects invalid UTF-8 later). It never under-counts the final payload.
func exactOrWorstJSONStringSize(s string) int {
	if !utf8.ValidString(s) {
		return encodedJSONStringSize(len(s))
	}
	return escapedJSONStringSize(s) + 2
}
