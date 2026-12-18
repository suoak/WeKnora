package types

import (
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
	operation    *wikiNativeOperationRestriction
	statement    atomic.Pointer[gorm.Statement]
}

type wikiNativeExecutionStamp struct {
	lease *wikiNativeExecution
	stmt  *gorm.Statement
}

func wikiNativeSamePool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() &&
		!(t.Kind() == reflect.Pointer && (reflect.ValueOf(a).IsNil() || reflect.ValueOf(b).IsNil())) && a == b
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

// This compares CODE pointers only, not closure values or captured state.
// Same-code foreign closures can pass this readiness check. Actual executing
// closures must independently bind their exact installation and lease stamp.
// No general closure-identity or privileged callback-mutation defense is claimed.
func wikiNativeSameCallbackCode(a, b func(*gorm.DB)) bool {
	return a != nil && b != nil && reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func (p *legacyReadGuardPlugin) wikiNativeCallbackCodeReady(db *gorm.DB) bool {
	if p == nil || db == nil || db.Config == nil || db.Config.Plugins[legacyReadGuardSetting] != p {
		return false
	}
	return wikiNativeSameCallbackCode(db.Callback().Query().Get(wikiNativeExecutionGateName), p.nativeQuery) &&
		wikiNativeSameCallbackCode(db.Callback().Row().Get(wikiNativeExecutionGateName), p.nativeRow) &&
		wikiNativeSameCallbackCode(db.Callback().Raw().Get(wikiNativeExecutionGateName), p.nativeRaw) &&
		wikiNativeSameCallbackCode(db.Callback().Query().Get(legacyReadGuardSetting), p.filter) &&
		wikiNativeSameCallbackCode(db.Callback().Row().Get(legacyReadGuardSetting), p.filter) &&
		p.nativeAfterQueryReady(db)
}

func (p *legacyReadGuardPlugin) wikiNativeValidateLease(db *gorm.DB, lease *wikiNativeExecution) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return errWikiNativeReadUnsupported
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	bound, marked, err := wikiNativeRestrictionState(db)
	if err != nil {
		return err
	}
	if !marked || bound != lease || lease == nil || lease.entered.Load() && lease.statement.Load() != db.Statement {
		return errWikiNativeReadUnsupported
	}
	if lease == nil || lease.installation != p || !lease.active.Load() || !p.wikiNativeCallbackCodeReady(db) ||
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
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return errWikiNativeReadUnsupported
	}
	lease, marked, err := wikiNativeRestrictionState(db)
	if err != nil {
		return err
	}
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
		if tx.Statement.Context == nil {
			_ = tx.AddError(errWikiNativeReadUnsupported)
			return
		}
		lease, marked, err := wikiNativeRestrictionState(tx)
		if err != nil {
			_ = tx.AddError(err)
			return
		}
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
		lease.statement.Store(tx.Statement)
		tx.Statement.Settings.Store(wikiNativeExecutionStampKey{}, wikiNativeExecutionStamp{lease: lease, stmt: tx.Statement})
	}
	// Row/Rows/Scan and Raw/Exec are outside the closed Count/Find grammar.
	// Reject before their SQL callbacks, even for a prebuilt SQL statement.
	deny := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		if tx.Statement.Context == nil {
			_ = tx.AddError(errWikiNativeReadUnsupported)
			return
		}
		if _, marked, stateErr := wikiNativeRestrictionState(tx); marked {
			if stateErr != nil {
				_ = tx.AddError(stateErr)
				return
			}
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
