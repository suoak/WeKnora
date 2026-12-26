package businessdata

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// CleanupResult is the bounded, content-free outcome of one retention run.
type CleanupResult struct {
	OperationID string
	Cutoff      time.Time
	Deleted     int64
	CursorTime  time.Time
	CursorID    string
	AlreadyDone bool
}

// CleanupQueryLogsWithPolicy uses the current authoritative PG retention in
// the same transaction as cleanup. A missing/invalid policy deletes nothing.
func (a *PGBeginAdmission) CleanupQueryLogsWithPolicy(
	ctx context.Context, operationID string, batchLimit int,
) (CleanupResult, error) {
	return a.CleanupQueryLogs(ctx, operationID, 1, batchLimit)
}

// CleanupQueryLogs deletes at most batchLimit terminal query-log rows older
// than the fixed PG-clock cutoff (at least retainDays and the current PG
// policy retention, whichever is longer), excluding rows with an
// active (non-terminal) lease or a pending/conflicting outbox reference.
// The delete, cursor, counts and run record commit in one maintenance-pool
// transaction; operation_id makes a retry idempotent and a crash rolls back
// every effect. Rows still started/unfinalized are never deleted.
func (a *PGBeginAdmission) CleanupQueryLogs(
	ctx context.Context,
	operationID string,
	retainDays int,
	batchLimit int,
) (CleanupResult, error) {
	if a == nil || a.pools == nil || a.pools.maintenance == nil {
		return CleanupResult{}, codeError(CodeCoordinatorUnavailable)
	}
	if operationID == "" || len(operationID) > 128 || containsControl(operationID) {
		return CleanupResult{}, codeError(CodeInvalidArguments)
	}
	if retainDays < 1 || retainDays > DefaultRetainDays {
		return CleanupResult{}, codeError(CodeInvalidArguments)
	}
	if batchLimit < 1 || batchLimit > 500 {
		batchLimit = 500
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithoutCancel(ctx)
	deadline := a.now().Add(PGTxBudgetCap)
	var out CleanupResult
	err := a.pools.withMaintenanceTx(ctx, deadline, "", func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
		// Read the authoritative policy version (FOR SHARE, policy before log
		// rows per the normative lock order) so the run record states the
		// policy version retention executed under, never a literal.
		var policyVersion int64
		var policyRetainDays int
		if err := tx.QueryRowContext(txCtx, `
SELECT version, retain_days FROM business_data_policy WHERE namespace = $1 FOR SHARE`,
			PGNamespaceDefault).Scan(&policyVersion, &policyRetainDays); err != nil {
			return classifyPGError(err)
		}
		if policyVersion < 1 || policyRetainDays < 1 || policyRetainDays > DefaultRetainDays {
			return codeError(CodeCoordinatorUnavailable)
		}
		// Explicit callers may retain longer, never delete earlier than policy.
		effectiveRetainDays := max(retainDays, policyRetainDays)
		var cutoff time.Time
		if err := tx.QueryRowContext(txCtx, `
SELECT date_trunc('second', clock_timestamp()) - ($1::int * INTERVAL '1 day')`,
			effectiveRetainDays).Scan(&cutoff); err != nil {
			return classifyPGError(err)
		}
		// Record the run first (idempotent by operation_id). If it already
		// completed, return the recorded outcome without re-deleting.
		var state string
		var deleted int64
		var cursorTime sql.NullTime
		var cursorID sql.NullString
		err := tx.QueryRowContext(txCtx, `
INSERT INTO business_data_cleanup_runs
  (operation_id, fixed_cutoff, policy_version, cursor_time, cursor_id, deleted_logs, state, attempts)
VALUES ($1, $2, $3, NULL, NULL, 0, 'running', 1)
ON CONFLICT (operation_id) DO NOTHING
RETURNING state, deleted_logs, cursor_time, cursor_id`, operationID, cutoff, policyVersion).
			Scan(&state, &deleted, &cursorTime, &cursorID)
		if errors.Is(err, sql.ErrNoRows) {
			// Existing operation: either already completed (idempotent) or
			// concurrently running (refuse).
			var prevState string
			var prevDeleted int64
			var prevCutoff time.Time
			var prevCursorTime sql.NullTime
			var prevCursorID sql.NullString
			if qerr := tx.QueryRowContext(txCtx, `
SELECT state, deleted_logs, fixed_cutoff, cursor_time, cursor_id
FROM business_data_cleanup_runs WHERE operation_id = $1 FOR UPDATE`, operationID).
				Scan(&prevState, &prevDeleted, &prevCutoff, &prevCursorTime, &prevCursorID); qerr != nil {
				return classifyPGError(qerr)
			}
			if prevState == "done" {
				out = CleanupResult{
					OperationID: operationID, Cutoff: prevCutoff, Deleted: prevDeleted,
					CursorTime: prevCursorTime.Time, CursorID: prevCursorID.String,
					AlreadyDone: true,
				}
				return nil
			}
			return codeError(CodeCoordinatorUnavailable)
		}
		if err != nil {
			return classifyPGError(err)
		}
		// Select bounded eligible IDs in deterministic order.
		rows, err := tx.QueryContext(txCtx, `
SELECT q.query_id::text, q.ended_at
FROM business_data_query_logs q
WHERE q.ended_at IS NOT NULL AND q.ended_at < $1
  AND q.status NOT IN ('started', 'executing')
  AND NOT EXISTS (
    SELECT 1 FROM business_data_query_leases l
    WHERE l.query_id = q.query_id AND l.terminal_at IS NULL)
  AND NOT EXISTS (
    SELECT 1 FROM business_data_usage_outbox o
    WHERE o.query_id = q.query_id AND o.state IN ('pending', 'conflicting'))
ORDER BY q.ended_at ASC, q.query_id ASC
LIMIT $2`, cutoff, batchLimit)
		if err != nil {
			return classifyPGError(err)
		}
		var ids []string
		var lastEnded time.Time
		for rows.Next() {
			var id string
			var ended time.Time
			if serr := rows.Scan(&id, &ended); serr != nil {
				_ = rows.Close()
				return classifyPGError(serr)
			}
			ids = append(ids, id)
			lastEnded = ended
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return classifyPGError(rerr)
		}
		_ = rows.Close()
		if len(ids) == 0 {
			_, uerr := tx.ExecContext(txCtx, `
UPDATE business_data_cleanup_runs SET state = 'done', ended_at = clock_timestamp(),
  deleted_logs = 0, cursor_time = NULL, cursor_id = NULL
WHERE operation_id = $1`, operationID)
			if uerr != nil {
				return classifyPGError(uerr)
			}
			out = CleanupResult{OperationID: operationID, Cutoff: cutoff}
			return nil
		}
		placeholders := sqlPlaceholders(2, len(ids))
		args := make([]any, 0, len(ids)+1)
		args = append(args, cutoff)
		for _, id := range ids {
			args = append(args, id)
		}
		// Delete only rows that still satisfy every eligibility predicate in
		// this same transaction/snapshot.
		res, derr := tx.ExecContext(txCtx, `
DELETE FROM business_data_query_logs
WHERE query_id::text IN (`+placeholders+`)
  AND ended_at IS NOT NULL AND ended_at < $1
  AND status NOT IN ('started', 'executing')
  AND NOT EXISTS (
    SELECT 1 FROM business_data_query_leases l
    WHERE l.query_id = business_data_query_logs.query_id AND l.terminal_at IS NULL)
  AND NOT EXISTS (
    SELECT 1 FROM business_data_usage_outbox o
    WHERE o.query_id = business_data_query_logs.query_id
      AND o.state IN ('pending', 'conflicting'))`, args...)
		if derr != nil {
			return classifyPGError(derr)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return classifyPGError(aerr)
		}
		lastID := ids[len(ids)-1]
		cursorTime = sql.NullTime{Time: lastEnded, Valid: true}
		cursorID = sql.NullString{String: lastID, Valid: true}
		if _, uerr := tx.ExecContext(txCtx, `
UPDATE business_data_cleanup_runs SET state = 'done', ended_at = clock_timestamp(),
  deleted_logs = $2, cursor_time = $3, cursor_id = $4
WHERE operation_id = $1`, operationID, affected, cursorTime, cursorID); uerr != nil {
			return classifyPGError(uerr)
		}
		out = CleanupResult{
			OperationID: operationID, Cutoff: cutoff, Deleted: affected,
			CursorTime: cursorTime.Time, CursorID: cursorID.String,
		}
		return nil
	})
	if err != nil {
		return CleanupResult{}, err
	}
	return out, nil
}
