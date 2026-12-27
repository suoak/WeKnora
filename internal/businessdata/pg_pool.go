package businessdata

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // pgx database/sql driver for bounded PG pools
)

// Frozen PG resource-protection constants from the contract (10-H / rev1.1).
// They are internal protection limits and never change the 13 policy defaults.
const (
	PGBusinessPoolMaxOpen    = 4
	PGBusinessPoolIdle       = 1
	PGMaintenancePoolMaxOpen = 1
	PGMaintenancePoolIdle    = 0
	PGConnAcquireTimeout     = 100 * time.Millisecond
	PGLockTimeout            = 300 * time.Millisecond
	PGStatementTimeout       = 1000 * time.Millisecond
	PGTxBudgetCap            = time.Second
	PGNamespaceDefault       = "business_data"
)

// CommitUncertainError reports that a PG COMMIT outcome is unknown (driver or
// network failure while the commit was in flight). Callers must discard all
// candidate bytes, must never replay SQL or retry admission, and must
// quarantine the local transport. The error never carries driver text.
type CommitUncertainError struct {
	queryID string
}

func (e *CommitUncertainError) Error() string { return "PG_COMMIT_UNCERTAIN" }

// QueryID returns the server-issued query identifier for reconciliation.
func (e *CommitUncertainError) QueryID() string {
	if e == nil {
		return ""
	}
	return e.queryID
}

// PGPools owns the two dedicated bounded SQL pools for the business-data
// control plane: the business pool (max_open=4, idle=1) used by attempt,
// admission, lease and finalizer transactions, and the maintenance pool
// (max_open=1, idle=0) used only by recovery/outbox/cleanup. Both connect to
// the same approved PG primary over separate *sql.DB instances; neither uses
// the application pool.
type PGPools struct {
	// Runtime deployments always install a boundary, even without a binding.
	// The standalone engine remains source-agnostic; the application runtime
	// always installs this deployment boundary.
	sourceBoundary *sourceBoundary
	business       *sql.DB
	maintenance    *sql.DB
	// bizSlots enforces non-blocking in-flight <=4 local protection so a
	// request never queues unboundedly inside database/sql.
	bizSlots chan struct{}
	now      NowFunc

	// Test-only fault hooks; never set by production wiring.
	testBeforeCommit            func() error
	testAfterWritesBeforeCommit func() error
	testAfterCommitBeforeAck    func() error
}

// OpenPGPools validates a server-approved PostgreSQL DSN and opens the two
// bounded pools. SQLite/Lite DSNs are rejected before any connection attempt:
// Lite must never install PG adapters or run business queries.
func OpenPGPools(ctx context.Context, dsn string, now NowFunc) (*PGPools, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !isPostgresDSN(dsn) {
		return nil, codeError(CodeBusinessDataUnsupported)
	}
	if now == nil {
		now = time.Now
	}
	business, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	maintenance, err := sql.Open("pgx", dsn)
	if err != nil {
		_ = business.Close()
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	business.SetMaxOpenConns(PGBusinessPoolMaxOpen)
	business.SetMaxIdleConns(PGBusinessPoolIdle)
	maintenance.SetMaxOpenConns(PGMaintenancePoolMaxOpen)
	maintenance.SetMaxIdleConns(PGMaintenancePoolIdle)
	p := &PGPools{
		business:    business,
		maintenance: maintenance,
		bizSlots:    make(chan struct{}, PGBusinessPoolMaxOpen),
		now:         now,
	}
	// A short bounded connectivity check fails closed without leaking DSN or
	// driver details.
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := business.PingContext(checkCtx); err != nil {
		_ = p.Close()
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	if err := maintenance.PingContext(checkCtx); err != nil {
		_ = p.Close()
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	return p, nil
}

// isPostgresDSN accepts only explicit PostgreSQL URL DSNs.
func isPostgresDSN(dsn string) bool {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	return strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://")
}

// Close closes both dedicated pools.
func (p *PGPools) Close() error {
	if p == nil {
		return nil
	}
	var first error
	if p.business != nil {
		if err := p.business.Close(); err != nil && first == nil {
			first = err
		}
	}
	if p.maintenance != nil {
		if err := p.maintenance.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// pgTxTiming carries the per-transaction bounded timeouts actually applied.
type pgTxTiming struct {
	LockTimeoutMS int
	StmtTimeoutMS int
}

// txPlan computes the transaction context deadline as
// min(invocation absolute deadline, now + 1s). A deadline with less than 1ms
// remaining refuses before starting any transaction (0 is never passed).
func (p *PGPools) txPlan(deadline time.Time) (time.Time, time.Duration, bool) {
	now := p.now()
	if deadline.IsZero() {
		deadline = now.Add(PGTxBudgetCap)
	}
	remaining := deadline.Sub(now)
	if remaining < time.Millisecond {
		return time.Time{}, 0, false
	}
	budget := remaining
	if budget > PGTxBudgetCap {
		budget = PGTxBudgetCap
	}
	return now.Add(budget), remaining, true
}

func clampTimeoutMS(d time.Duration, capMS int) int {
	ms := d.Milliseconds()
	if ms < 1 {
		return 1
	}
	if ms > int64(capMS) {
		return capMS
	}
	return int(ms)
}

type pgTxFunc func(ctx context.Context, tx *sql.Tx, timing pgTxTiming) error

// withBusinessTx runs fn inside one bounded READ COMMITTED transaction on the
// business pool with non-blocking local slot refusal and bounded timeouts.
func (p *PGPools) withBusinessTx(
	ctx context.Context,
	deadline time.Time,
	queryID string,
	fn pgTxFunc,
) error {
	if p == nil || p.business == nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Non-blocking local in-flight protection: never queue unboundedly.
	select {
	case p.bizSlots <- struct{}{}:
	default:
		return codeError(CodeCoordinatorUnavailable)
	}
	defer func() { <-p.bizSlots }()

	acquireBudget := PGConnAcquireTimeout
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, acquireBudget)
	conn, err := p.business.Conn(acquireCtx)
	cancelAcquire()
	if err != nil {
		// Pool saturation/acquire timeout is a local coordinator resource
		// refusal, never a query timeout or unbounded queue.
		return codeError(CodeCoordinatorUnavailable)
	}
	defer func() { _ = conn.Close() }()
	if p.sourceBoundary != nil {
		ctx = context.WithValue(ctx, sourceBoundaryKey{}, p.sourceBoundary)
	}
	return p.runBoundedTx(ctx, conn, deadline, queryID, fn)
}

// withMaintenanceTx runs one bounded READ COMMITTED transaction on the
// single-connection maintenance pool (open=1, idle=0). Recovery, outbox and
// cleanup share this pool; it never uses the business pool.
func (p *PGPools) withMaintenanceTx(
	ctx context.Context,
	deadline time.Time,
	queryID string,
	fn pgTxFunc,
) error {
	if p == nil || p.maintenance == nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	acquireCtx, cancelAcquire := context.WithTimeout(ctx, PGConnAcquireTimeout)
	conn, err := p.maintenance.Conn(acquireCtx)
	cancelAcquire()
	if err != nil {
		return codeError(CodeCoordinatorUnavailable)
	}
	defer func() { _ = conn.Close() }()
	return p.runBoundedTx(ctx, conn, deadline, queryID, fn)
}

func (p *PGPools) runBoundedTx(
	parent context.Context,
	conn *sql.Conn,
	deadline time.Time,
	queryID string,
	fn pgTxFunc,
) error {
	txDeadline, _, ok := p.txPlan(deadline)
	if !ok {
		return codeError(CodeCoordinatorUnavailable)
	}
	txCtx, cancel := context.WithDeadline(parent, txDeadline)
	defer cancel()
	tx, err := conn.BeginTx(txCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return classifyPGError(err)
	}
	// Recompute remaining after BEGIN; both values are positive bounded
	// integers in milliseconds (never 0, never interpolated from text).
	remaining := deadline.Sub(p.now())
	if remaining < time.Millisecond {
		_ = tx.Rollback()
		return codeError(CodeCoordinatorUnavailable)
	}
	timing := pgTxTiming{
		LockTimeoutMS: clampTimeoutMS(remaining, int(PGLockTimeout/time.Millisecond)),
		StmtTimeoutMS: clampTimeoutMS(remaining, int(PGStatementTimeout/time.Millisecond)),
	}
	if _, err := tx.ExecContext(txCtx,
		"SET LOCAL lock_timeout = "+strconv.Itoa(timing.LockTimeoutMS)); err != nil {
		_ = tx.Rollback()
		return classifyPGError(err)
	}
	if _, err := tx.ExecContext(txCtx,
		"SET LOCAL statement_timeout = "+strconv.Itoa(timing.StmtTimeoutMS)); err != nil {
		_ = tx.Rollback()
		return classifyPGError(err)
	}
	if p.testBeforeCommit != nil {
		if err := p.testBeforeCommit(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := fn(txCtx, tx, timing); err != nil {
		_ = tx.Rollback()
		return err
	}
	if p.testAfterWritesBeforeCommit != nil {
		if err := p.testAfterWritesBeforeCommit(); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if txCtx.Err() != nil {
		// The transaction context expired before COMMIT was sent: roll back
		// locally and report a definite non-commit failure.
		_ = tx.Rollback()
		return classifyPGError(txCtx.Err())
	}
	if err := tx.Commit(); err != nil {
		// The COMMIT was sent (or its acknowledgement was lost) while the
		// context was alive: outcome is unknown.
		return &CommitUncertainError{queryID: queryID}
	}
	if p.testAfterCommitBeforeAck != nil {
		if err := p.testAfterCommitBeforeAck(); err != nil {
			return &CommitUncertainError{queryID: queryID}
		}
	}
	return nil
}

// classifyPGError normalizes PG/driver failures into fixed codes. Driver text,
// DSNs, SQL and credentials never appear in the returned error.
func classifyPGError(err error) error {
	if err == nil {
		return nil
	}
	var codeErr *Error
	if errors.As(err, &codeErr) && codeErr.Code.Valid() {
		return codeErr
	}
	var uncertain *CommitUncertainError
	if errors.As(err, &uncertain) {
		return uncertain
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "55P03", "40P01", "22P02", "23514":
			return codeError(CodeCoordinatorUnavailable)
		case "57014":
			return codeError(CodeTimedOut)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return codeError(CodeTimedOut)
	}
	if errors.Is(err, context.Canceled) {
		return codeError(CodeCanceled)
	}
	return codeError(CodeCoordinatorUnavailable)
}

// sqlPlaceholders builds "$start,$start+1,..." for n arguments.
func sqlPlaceholders(start, n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(start + i))
	}
	return b.String()
}
