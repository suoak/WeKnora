package businessdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// Runtime governance helpers shared by the PG control plane and the later
// application wiring slice. They live in a separate file so the reviewed
// executor/catalog code stays unchanged.

const (
	outboxBatchMax         = 500
	outboxClaimWindow      = 60 * time.Second
	outboxSinkTimeout      = 10 * time.Second
	outboxRetryInitial     = time.Minute
	outboxRetrySecond      = 5 * time.Minute
	outboxRetryThird       = 15 * time.Minute
	outboxRetryMax         = time.Hour
	outboxDeliveryFailCode = "COORDINATOR_UNAVAILABLE"
)

// LoadGrant reads the live VerifiedGrant snapshot for one user and one
// enabled, non-tombstoned source in a short bounded business-pool
// transaction. Disabled, tombstoned, missing or malformed sources fail closed
// with SOURCE_UNAVAILABLE. A user with no active grants yields an empty grant
// (Tables empty, GrantVersion 0) which callers must treat as denied via
// validAuthoritySnapshot. The returned grant carries no physical identifiers.
func (p *PGSourceConfigs) LoadGrant(ctx context.Context, userID, sourceID string) (VerifiedGrant, error) {
	if p == nil || p.Control == nil {
		return VerifiedGrant{}, codeError(CodeCoordinatorUnavailable)
	}
	if userID == "" || len(userID) > 128 || containsControl(userID) ||
		sourceID == "" || len(sourceID) > 128 || containsControl(sourceID) {
		return VerifiedGrant{}, codeError(CodeInvalidArguments)
	}
	if p.Control.pools == nil || p.Control.pools.business == nil {
		return VerifiedGrant{}, codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := p.now().Add(PGStatementTimeout)
	var grant VerifiedGrant
	err := p.Control.pools.withBusinessTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			owner, err := lockBusinessOwner(txCtx, tx, userID, false)
			if err != nil || !owner.allowed() {
				return codeError(CodePermissionDenied)
			}
			row, rerr := readSourceRowTx(txCtx, tx, sourceID, true)
			if rerr != nil {
				return codeError(CodeSourceUnavailable)
			}
			if !row.Enabled || row.Tombstone.Valid || row.ConfigVersion < 1 || row.CatalogVersion < 1 {
				return codeError(CodeSourceUnavailable)
			}
			var lerr error
			grant, lerr = loadGrantTx(txCtx, tx, userID, sourceID, row.ConfigVersion, row.CatalogVersion)
			return lerr
		})
	if err != nil {
		if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
			return VerifiedGrant{}, codeError(code)
		}
		return VerifiedGrant{}, codeError(CodeSourceUnavailable)
	}
	return grant, nil
}

// OutboxProjection is the typed view of one business_data_usage_outbox
// projection written atomically by Finalize. It carries only fixed
// attribution, status, counts and latency; it never contains SQL, parameters,
// rows or credentials.
type OutboxProjection struct {
	EventKey       string    `json:"event_key"`
	QueryID        string    `json:"query_id"`
	PrincipalType  string    `json:"principal_type"`
	PrincipalID    string    `json:"user_id"`
	APIKeyID       int64     `json:"api_key_id"`
	CallerTenantID *int64    `json:"caller_tenant_id,omitempty"`
	EntryPoint     string    `json:"entry_point"`
	ToolName       string    `json:"tool_name"`
	ClientName     string    `json:"client_name"`
	ClientVersion  string    `json:"client_version"`
	ClientSource   string    `json:"client_source"`
	TraceID        string    `json:"trace_id"`
	Status         string    `json:"status"`
	ErrorCode      string    `json:"error_code,omitempty"`
	Success        bool      `json:"success"`
	ReturnedRows   int64     `json:"returned_rows"`
	ResultBytes    int64     `json:"result_bytes"`
	LatencyMs      int64     `json:"latency_ms"`
	OccurredAt     time.Time `json:"occurred_at"`
}

// OutboxSink receives one delivered business usage projection. Implementations
// must be idempotent on EventKey and must never log parameters, results or
// credentials. A returned error leaves the outbox row pending for a later
// retry.
type OutboxSink interface {
	RecordBusinessUsage(ctx context.Context, projection OutboxProjection) error
}

type claimedOutboxRow struct {
	eventKey   string
	queryID    string
	projection string
	attempts   int
}

// DeliverOutbox claims and delivers up to limit pending outbox rows. limit is
// capped at 500. Each row is claimed in one short maintenance-pool transaction
// (attempts incremented, next_attempt_at moved forward to prevent concurrent
// claims), the sink is invoked OUTSIDE any PG transaction/lock, and the
// outcome is persisted in a separate short transaction:
//   - success: state set to sent, delivered_at recorded and last_code cleared;
//   - failure: state stays 'pending', attempts already incremented,
//     next_attempt_at pushed by a bounded backoff and last_code set to the
//     fixed COORDINATOR_UNAVAILABLE code;
//   - conflicting rows are never selected or sent.
//
// Re-running is idempotent: already-sent rows are skipped and a retry after a
// failure only picks rows whose next_attempt_at is due. It returns the number
// of rows marked sent.
func (a *PGBeginAdmission) DeliverOutbox(ctx context.Context, limit int, sink OutboxSink) (int, error) {
	if a == nil {
		return 0, codeError(CodeCoordinatorUnavailable)
	}
	if limit < 1 {
		return 0, codeError(CodeInvalidArguments)
	}
	if a.pools == nil || a.pools.maintenance == nil || sink == nil {
		return 0, codeError(CodeCoordinatorUnavailable)
	}
	if limit > outboxBatchMax {
		limit = outboxBatchMax
	}
	if ctx == nil {
		ctx = context.Background()
	}
	delivered := 0
	for i := 0; i < limit; i++ {
		row, found, err := a.claimOutboxRow(ctx)
		if err != nil {
			return delivered, err
		}
		if !found {
			break
		}
		projection, perr := parseOutboxProjection(row.eventKey, row.queryID, row.projection)
		if perr != nil {
			if ferr := a.failOutboxRow(ctx, row.eventKey, row.attempts); ferr != nil {
				return delivered, ferr
			}
			continue
		}
		sinkCtx, cancel := context.WithTimeout(ctx, outboxSinkTimeout)
		serr := sink.RecordBusinessUsage(sinkCtx, projection)
		cancel()
		if serr != nil {
			if ferr := a.failOutboxRow(ctx, row.eventKey, row.attempts); ferr != nil {
				return delivered, ferr
			}
			continue
		}
		sent, merr := a.markOutboxSent(ctx, row.eventKey)
		if merr != nil {
			return delivered, merr
		}
		if sent {
			delivered++
		}
	}
	return delivered, nil
}

func (a *PGBeginAdmission) claimOutboxRow(ctx context.Context) (claimedOutboxRow, bool, error) {
	var row claimedOutboxRow
	found := false
	deadline := a.now().Add(PGTxBudgetCap)
	err := a.pools.withMaintenanceTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			err := tx.QueryRowContext(txCtx, `
UPDATE business_data_usage_outbox o
SET attempts = o.attempts + 1,
    next_attempt_at = clock_timestamp() + ($1::int * INTERVAL '1 second'),
    updated_at = clock_timestamp()
WHERE o.event_key = (
  SELECT event_key FROM business_data_usage_outbox
  WHERE state = 'pending' AND next_attempt_at <= clock_timestamp()
  ORDER BY next_attempt_at ASC, event_key ASC
  LIMIT 1
  FOR UPDATE SKIP LOCKED
)
  AND o.state = 'pending'
RETURNING o.event_key, o.query_id::text, o.projection::text, o.attempts`,
				int(outboxClaimWindow/time.Second)).
				Scan(&row.eventKey, &row.queryID, &row.projection, &row.attempts)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return classifyPGError(err)
			}
			found = true
			return nil
		})
	if err != nil {
		return claimedOutboxRow{}, false, err
	}
	return row, found, nil
}

func (a *PGBeginAdmission) markOutboxSent(ctx context.Context, eventKey string) (bool, error) {
	deadline := a.now().Add(PGTxBudgetCap)
	updated := false
	err := a.pools.withMaintenanceTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			res, err := tx.ExecContext(txCtx, `
UPDATE business_data_usage_outbox
SET state = 'sent', delivered_at = clock_timestamp(), last_code = '',
    updated_at = clock_timestamp()
WHERE event_key = $1 AND state = 'pending'`, eventKey)
			if err != nil {
				return classifyPGError(err)
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return classifyPGError(err)
			}
			updated = affected == 1
			return nil
		})
	if err != nil {
		return false, err
	}
	return updated, nil
}

func (a *PGBeginAdmission) failOutboxRow(ctx context.Context, eventKey string, attempts int) error {
	delay := outboxRetryDelay(attempts)
	deadline := a.now().Add(PGTxBudgetCap)
	return a.pools.withMaintenanceTx(ctx, deadline, "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			_, err := tx.ExecContext(txCtx, `
UPDATE business_data_usage_outbox
SET next_attempt_at = clock_timestamp() + ($2::int * INTERVAL '1 second'),
    last_code = $3, updated_at = clock_timestamp()
WHERE event_key = $1 AND state = 'pending'`,
				eventKey, int(delay/time.Second), outboxDeliveryFailCode)
			return classifyPGError(err)
		})
}

func outboxRetryDelay(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return outboxRetryInitial
	case attempts == 2:
		return outboxRetrySecond
	case attempts == 3:
		return outboxRetryThird
	default:
		return outboxRetryMax
	}
}

func parseOutboxProjection(eventKey, queryID, raw string) (OutboxProjection, error) {
	var projection OutboxProjection
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&projection); err != nil {
		return OutboxProjection{}, errors.New("invalid outbox projection")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return OutboxProjection{}, errors.New("invalid outbox projection")
	}
	if projection.EventKey == "" || projection.EventKey != eventKey ||
		projection.QueryID == "" || projection.QueryID != queryID {
		return OutboxProjection{}, errors.New("outbox projection identity mismatch")
	}
	return projection, nil
}
