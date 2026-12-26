package repository

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"
)

type wikiSourceGuardTransactionKey struct{}
type wikiSourceGuardTransaction struct {
	root   gorm.ConnPool
	tx     gorm.ConnPool
	active atomic.Bool
	reads  atomic.Int64
}

var wikiSourceGuardInstallMu sync.Mutex
var wikiSourceGuardInitializations sync.Map

type wikiSourceGuardInitialization struct{ err error }

const wikiSourceGuardCallback = "wiki:source_guard_transaction"

// Register only through explicit startup initialization before this root is served.
// The callback changes only the connection for a private, live guard context;
// ordinary SQL, tenant/ACL/native guards and the root connection pool remain
// unchanged. The callback registry is shared by sessions on this database root.
func registerWikiSourceGuardCallbacks(db *gorm.DB) error {
	if db == nil {
		return ErrWikiCheckpointUnavailable
	}
	route := func(frame *gorm.DB) {
		if frame.Statement == nil || frame.Statement.Context == nil {
			return
		}
		bound, ok := frame.Statement.Context.Value(wikiSourceGuardTransactionKey{}).(*wikiSourceGuardTransaction)
		if !ok {
			return
		}
		if !bound.active.Load() || frame.Statement.Context.Err() != nil {
			if err := frame.Statement.Context.Err(); err != nil {
				frame.AddError(err)
			} else {
				frame.AddError(ErrWikiCheckpointUnavailable)
			}
			return
		}
		if !sameWikiSourceGuardPool(frame.Config.ConnPool, bound.root) {
			frame.AddError(ErrWikiCheckpointUnavailable)
			return
		}
		// Only server-owned read statements belong to SourceGuard. Explicit raw
		// writes, batches and unknown statement kinds fail closed before execution.
		if sql := strings.TrimSpace(frame.Statement.SQL.String()); sql != "" {
			sql = strings.TrimSuffix(sql, ";")
			words := strings.Fields(sql)
			if len(words) == 0 || !strings.EqualFold(words[0], "SELECT") || strings.Contains(sql, ";") {
				frame.AddError(ErrWikiCheckpointUnavailable)
				return
			}
		}
		if _, alreadyTx := frame.Statement.ConnPool.(gorm.TxCommitter); alreadyTx {
			if !sameWikiSourceGuardPool(frame.Statement.ConnPool, bound.tx) {
				frame.AddError(ErrWikiCheckpointUnavailable)
				return
			}
			// A child statement already on this exact outer transaction is safe;
			// never assign over any existing transaction connection.
			bound.reads.Add(1)
			return
		}
		if !sameWikiSourceGuardPool(frame.Statement.ConnPool, bound.root) {
			frame.AddError(ErrWikiCheckpointUnavailable)
			return
		}
		frame.Statement.ConnPool = bound.tx
		bound.reads.Add(1)
	}
	denyWrite := func(frame *gorm.DB) {
		if frame.Statement != nil && frame.Statement.Context != nil && frame.Statement.Context.Value(wikiSourceGuardTransactionKey{}) != nil {
			frame.AddError(ErrWikiCheckpointUnavailable)
		}
	}
	if db.Callback().Query().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Query().Before("*").Register(wikiSourceGuardCallback, route); err != nil {
			return err
		}
	}
	if db.Callback().Row().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Row().Before("*").Register(wikiSourceGuardCallback, route); err != nil {
			return err
		}
	}
	if db.Callback().Raw().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Raw().Before("*").Register(wikiSourceGuardCallback, route); err != nil {
			return err
		}
	}
	if db.Callback().Create().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Create().Before("*").Register(wikiSourceGuardCallback, denyWrite); err != nil {
			return err
		}
	}
	if db.Callback().Update().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Update().Before("*").Register(wikiSourceGuardCallback, denyWrite); err != nil {
			return err
		}
	}
	if db.Callback().Delete().Get(wikiSourceGuardCallback) == nil {
		if err := db.Callback().Delete().Before("*").Register(wikiSourceGuardCallback, denyWrite); err != nil {
			return err
		}
	}
	return nil
}

func withWikiSourceGuardTransaction(ctx context.Context, root, tx *gorm.DB, guard func(context.Context) error) error {
	if root == nil || tx == nil || root.Config == nil || tx.Statement == nil || guard == nil || wikiSourceGuardInitializationError(root) != nil {
		return ErrWikiCheckpointUnavailable
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrWikiCheckpointUnavailable
	}
	bound := &wikiSourceGuardTransaction{root: root.Config.ConnPool, tx: tx.Statement.ConnPool}
	bound.active.Store(true)
	defer bound.active.Store(false)
	if err := guard(context.WithValue(ctx, wikiSourceGuardTransactionKey{}, bound)); err != nil {
		return err
	}
	if bound.reads.Load() == 0 {
		return ErrWikiCheckpointUnavailable
	}
	return nil
}

func sameWikiSourceGuardPool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() && a == b
}

// InitializeWikiSourceGuardTransactions must be called once on a newly opened
// root before it is published or queried concurrently. Constructors never call
// it. Repeated calls after initialization only read synchronized status; errors
// are cached and cannot cause a later registration retry on a live database.
func InitializeWikiSourceGuardTransactions(db *gorm.DB) error {
	if db == nil || db.Config == nil || db.Statement == nil {
		return ErrWikiCheckpointUnavailable
	}
	if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx {
		return ErrWikiCheckpointUnavailable
	}
	key := db.Callback()
	if value, ok := wikiSourceGuardInitializations.Load(key); ok {
		return value.(wikiSourceGuardInitialization).err
	}
	wikiSourceGuardInstallMu.Lock()
	defer wikiSourceGuardInstallMu.Unlock()
	if value, ok := wikiSourceGuardInitializations.Load(key); ok {
		return value.(wikiSourceGuardInitialization).err
	}
	err := registerWikiSourceGuardCallbacks(db)
	wikiSourceGuardInitializations.Store(key, wikiSourceGuardInitialization{err: err})
	return err
}

func wikiSourceGuardInitializationError(db *gorm.DB) error {
	if db == nil || db.Config == nil {
		return ErrWikiCheckpointUnavailable
	}
	value, ok := wikiSourceGuardInitializations.Load(db.Callback())
	if !ok {
		return ErrWikiCheckpointUnavailable
	}
	return value.(wikiSourceGuardInitialization).err
}
