package businessdata

import (
	"context"
	"database/sql"
)

// RecordDelivery records transport acceptance separately from execution.
// It never retries SQL or changes terminal audit/outbox results. "sent" means
// the HTTP writer accepted the complete frozen packet, not a client receipt.
func (s *Service) RecordDelivery(ctx context.Context, queryID string, accepted bool) error {
	if s == nil || s.control == nil || s.control.pools == nil {
		return codeError(CodeAuditUnavailable)
	}
	if !validQueryID(queryID) {
		return codeError(CodeInvalidArguments)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	state := "transport_failed"
	if accepted {
		state = "sent"
	}
	return s.control.pools.withMaintenanceTx(context.WithoutCancel(ctx), s.now().Add(PGTxBudgetCap), queryID,
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			result, err := tx.ExecContext(txCtx, `UPDATE business_data_query_logs
SET delivery_state=$2 WHERE query_id=$1 AND ended_at IS NOT NULL AND delivery_state='pending'`, queryID, state)
			if err != nil {
				return classifyPGError(err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return codeError(CodeAuditUnavailable)
			}
			if count == 1 {
				return nil
			}
			var current string
			if err := tx.QueryRowContext(txCtx, `SELECT delivery_state FROM business_data_query_logs
WHERE query_id=$1 AND ended_at IS NOT NULL`, queryID).Scan(&current); err != nil || current != state {
				return codeError(CodeAuditUnavailable)
			}
			return nil
		})
}
