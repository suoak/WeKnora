package service

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// wikiHoldAlertCounts is observational only. Neither age nor a quiet span is
// proof of an orphaned lease, unused model budget, or idempotent continuation.
func wikiHoldAlertCounts(held []types.Knowledge, heartbeat map[string]time.Time,
	now time.Time, threshold time.Duration,
) (delayed, stalled, reviewRequired int) {
	if heartbeat == nil {
		return
	}
	for _, k := range held {
		last := k.UpdatedAt
		if beat := heartbeat[k.ID]; beat.After(last) {
			last = beat
		}
		if last.IsZero() || last.After(now) {
			continue
		}
		age := now.Sub(last)
		switch {
		case age >= wikiHoldLimit:
			reviewRequired++
		case age >= 24*time.Hour && age >= threshold:
			stalled++
		case age >= threshold:
			delayed++
		}
	}
	return
}

func reportWikiHoldAlerts(ctx context.Context, held []types.Knowledge,
	heartbeat map[string]time.Time, now time.Time, threshold time.Duration,
) {
	if len(held) > 0 && heartbeat == nil {
		logger.Warnf(ctx, "[Housekeeping] wiki_hold severity=unknown count=%d progress_probe=unavailable", len(held))
		return
	}
	delayed, stalled, review := wikiHoldAlertCounts(held, heartbeat, now, threshold)
	if delayed > 0 {
		logger.Warnf(ctx, "[Housekeeping] wiki_hold severity=delayed count=%d", delayed)
	}
	if stalled > 0 {
		logger.Errorf(ctx, "[Housekeeping] wiki_hold severity=stalled count=%d progress_age_at_least=24h", stalled)
	}
	if review > 0 {
		logger.Errorf(ctx, "[Housekeeping] wiki_hold severity=review_required count=%d "+
			"progress_age_at_least=48h continuation_requires="+
			"exact_operation_original_budget_paid_call_idempotence", review)
	}
}
