package types

import (
	"context"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

const wikiNativeExecutionGateName = "knowhub.wiki_native_closed_execution"

type (
	wikiNativeExecutionKey      struct{}
	wikiNativeExecutionStampKey struct{}
)

// This is an additional execution restriction, NOT final read authority. There
// is deliberately no production issuer yet. Passing it does not skip the
// legacy/private/source/metadata filters or create a verified-page guard.
// A future private composition must finish full source/parent/receipt proof
// before executing anything, and release/freshly revalidate before returning.
type wikiNativeExecution struct {
	installation *legacyReadGuardPlugin
	pool         gorm.ConnPool
	authority    WikiReadAuthoritySnapshot
	recipe       wikiNativeReadRecipe
	destination  any
	active       atomic.Bool
	entered      atomic.Bool
}

type wikiNativeExecutionStamp struct {
	lease *wikiNativeExecution
	stmt  *gorm.Statement
}

func wikiNativeExecutionFrom(ctx context.Context) (*wikiNativeExecution, bool) {
	if ctx == nil {
		return nil, false
	}
	value := ctx.Value(wikiNativeExecutionKey{})
	lease, ok := value.(*wikiNativeExecution)
	return lease, value != nil || ok
}

func wikiNativeSamePool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() && a == b
}

func wikiNativeSameDestination(a, b any) bool {
	switch value := a.(type) {
	case *int64:
		actual, ok := b.(*int64)
		return ok && value != nil && value == actual
	case *[]*WikiPage:
		actual, ok := b.(*[]*WikiPage)
		return ok && value != nil && value == actual
	}
	return false
}

// Code identities are checked ONLY to detect removed/replaced installed
// callbacks. They do not represent caller/policy identity. Each executing
// closure additionally binds its exact installation object and lease stamp.
func wikiNativeSameCallback(a, b func(*gorm.DB)) bool {
	return a != nil && b != nil && reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func (p *legacyReadGuardPlugin) wikiNativeCallbacksReady(db *gorm.DB) bool {
	if p == nil || db == nil || db.Config == nil || db.Config.Plugins[legacyReadGuardSetting] != p {
		return false
	}
	return wikiNativeSameCallback(db.Callback().Query().Get(wikiNativeExecutionGateName), p.nativeQuery) &&
		wikiNativeSameCallback(db.Callback().Row().Get(wikiNativeExecutionGateName), p.nativeRow) &&
		wikiNativeSameCallback(db.Callback().Raw().Get(wikiNativeExecutionGateName), p.nativeRaw) &&
		wikiNativeSameCallback(db.Callback().Query().Get(legacyReadGuardSetting), p.filter) &&
		wikiNativeSameCallback(db.Callback().Row().Get(legacyReadGuardSetting), p.filter)
}

func (p *legacyReadGuardPlugin) wikiNativeValidateLease(db *gorm.DB, lease *wikiNativeExecution) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return errWikiNativeReadUnsupported
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	if lease == nil || lease.installation != p || !lease.active.Load() || !p.wikiNativeCallbacksReady(db) ||
		db.Dialector == nil || db.Name() != "sqlite" || !wikiNativeSamePool(lease.pool, db.Statement.ConnPool) ||
		!lease.authority.Matches(db.Statement.Context) || !wikiNativeSameDestination(lease.destination, db.Statement.Dest) {
		return errWikiNativeReadUnsupported
	}
	if _, transaction := db.Statement.ConnPool.(gorm.TxCommitter); !transaction {
		return errWikiNativeReadUnsupported
	}
	return nil
}

func (p *legacyReadGuardPlugin) wikiNativeLegacyGate(db *gorm.DB) error {
	lease, marked := wikiNativeExecutionFrom(db.Statement.Context)
	if !marked {
		return nil
	}
	if err := p.wikiNativeValidateLease(db, lease); err != nil {
		return err
	}
	value, present := db.Statement.Settings.Load(wikiNativeExecutionStampKey{})
	stamp, ok := value.(wikiNativeExecutionStamp)
	if !present || !ok || stamp.lease != lease || stamp.stmt != db.Statement || !lease.entered.Load() {
		return errWikiNativeReadUnsupported
	}
	return nil
}

func (p *legacyReadGuardPlugin) installWikiNativeGates(db *gorm.DB) error {
	p.nativeQuery = func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		lease, marked := wikiNativeExecutionFrom(tx.Statement.Context)
		if !marked {
			return
		}
		if err := p.wikiNativeValidateLease(tx, lease); err != nil {
			_ = tx.AddError(err)
			return
		}
		if err := lease.recipe.matches(tx.Statement); err != nil {
			_ = tx.AddError(err)
			return
		}
		if !lease.entered.CompareAndSwap(false, true) {
			_ = tx.AddError(errWikiNativeReadUnsupported)
			return
		}
		tx.Statement.Settings.Store(wikiNativeExecutionStampKey{}, wikiNativeExecutionStamp{lease: lease, stmt: tx.Statement})
	}
	// Row/Rows/Scan and Raw/Exec are outside the closed Count/Find grammar.
	// Reject before their SQL callbacks, even for a prebuilt SQL statement.
	deny := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		if _, marked := wikiNativeExecutionFrom(tx.Statement.Context); marked {
			if err := tx.Statement.Context.Err(); err != nil {
				_ = tx.AddError(err)
			} else {
				_ = tx.AddError(errWikiNativeReadUnsupported)
			}
		}
	}
	p.nativeRow, p.nativeRaw = deny, deny
	if err := db.Callback().Query().Before("*").Register(wikiNativeExecutionGateName, p.nativeQuery); err != nil {
		return err
	}
	if err := db.Callback().Row().Before("*").Register(wikiNativeExecutionGateName, p.nativeRow); err != nil {
		return err
	}
	return db.Callback().Raw().Before("*").Register(wikiNativeExecutionGateName, p.nativeRaw)
}
