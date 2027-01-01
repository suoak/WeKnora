package types

import (
	"context"
	"sync/atomic"

	"gorm.io/gorm"
)

type syncLogAdmissionKey struct{}

// Private context state is installed by server admission, never decoded from
// task payloads. A retained run marks an uncertain enqueue; it grants no I/O.
type syncLogAdmission struct {
	source   string
	check    func(*gorm.DB, *DataSource, *SyncLog, bool) (bool, error)
	retained atomic.Value // string: the one durable run requiring lookup only
}

// WithSyncLogAdmissionGuard installs a server-owned transactional admission guard.
func WithSyncLogAdmissionGuard(ctx context.Context, source string,
	check func(*gorm.DB, *DataSource, *SyncLog, bool) (bool, error),
) context.Context {
	return context.WithValue(ctx, syncLogAdmissionKey{}, &syncLogAdmission{source: source, check: check})
}

// CheckSyncLogAdmission Called with the datasource row locked, before duplicate detection and again
// after the real SyncLog INSERT, within the SAME transaction. reserve=false
// rejects a previously consumed canary even when its old run is still running.
func CheckSyncLogAdmission(tx *gorm.DB, source *DataSource, log *SyncLog, reserve bool) error {
	guard, ok := tx.Statement.Context.Value(syncLogAdmissionKey{}).(*syncLogAdmission)
	if !ok {
		return nil // Other protocols retain their existing admission path.
	}
	if guard == nil || guard.check == nil || source == nil || log == nil ||
		guard.source != source.ID || log.DataSourceID != source.ID ||
		log.TenantID != source.TenantID || (reserve && log.ID == "") {
		return ErrStaleSyncExecution
	}
	retain, err := guard.check(tx, source, log, reserve)
	if err == nil && retain && reserve {
		guard.retained.Store(log.ID)
	}
	return err
}

// RetainSyncLogOnEnqueueFailure A successful CreateIfNoRunning must have returned before this is used. The
// marker alone never proves commit and is NOT worker or publication authority.
func RetainSyncLogOnEnqueueFailure(ctx context.Context, log *SyncLog) bool {
	guard, ok := ctx.Value(syncLogAdmissionKey{}).(*syncLogAdmission)
	if !ok || guard == nil || log == nil || guard.source != log.DataSourceID || log.ID == "" {
		return false
	}
	run, ok := guard.retained.Load().(string)
	return ok && run == log.ID
}
