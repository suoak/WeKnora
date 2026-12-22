package businessdata

import (
	"context"
	"errors"
	"time"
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
)

// NowFunc returns the current time. Production callers use time.Now; tests
// may inject a deterministic clock.
type NowFunc func() time.Time

// AttemptBudget is the shared total deadline of one business attempt. It is
// a value type; helpers never reset or extend it.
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

// Deadline returns the absolute end of the attempt. A zero Total yields a
// zero deadline, which Remaining treats as already expired.
func (b AttemptBudget) Deadline() time.Time {
	if b.Total <= 0 || b.StartedAt.IsZero() {
		return time.Time{}
	}
	return b.StartedAt.Add(b.Total)
}

// Remaining returns the time left before the total deadline at now. A
// non-positive result means the attempt is expired.
func (b AttemptBudget) Remaining(now time.Time) time.Duration {
	if b.Total <= 0 || b.StartedAt.IsZero() {
		return 0
	}
	return b.Deadline().Sub(now)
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
// are ignored.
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

// ScanRows consumes at most limit+1 rows from src into memory under the
// shared deadline and context. It returns:
//   - up to limit rows in QueryResult.Rows (detached copies)
//   - QueryResult.ObservedRows = actual rows consumed, including the extra
//     row read only to determine has_more
//   - QueryResult.HasMore = true when an extra row was observed
//
// On any context cancellation, shared-deadline expiry, row width mismatch or
// source error, all buffered rows are discarded and a fixed code is returned
// (CANCELED, TIMED_OUT, OUTPUT_ENCODING_ERROR, SOURCE_UNAVAILABLE). No row
// buffer is logged, stored or returned partially in those cases.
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
	if limit < 1 || limit > maxRows {
		if limit > maxRows {
			limit = maxRows
		} else {
			return QueryResult{}, codeError(CodeInvalidArguments)
		}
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
	discard := func(err error) (QueryResult, error) {
		result.Rows = nil
		result.ObservedRows = 0
		result.HasMore = false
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
		if len(row) != len(columns) {
			return discard(codeError(CodeOutputEncodingError))
		}
		if observed <= limit {
			copied := make(Row, len(row))
			copy(copied, row)
			result.Rows = append(result.Rows, copied)
		} else {
			result.HasMore = true
		}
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
