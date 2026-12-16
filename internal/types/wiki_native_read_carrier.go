package types

import (
	"context"
	"sync/atomic"

	"gorm.io/gorm"
)

const wikiNativeCarrierKey = "knowhub.wiki_native_private_restriction"

type (
	wikiNativeOperationKey       struct{}
	wikiNativeCarrierPresenceKey struct{}
)

// Restriction-only scaffold. No source, metadata membership or final read
// phase is issued here. The kernel does not yet exist; production has no caller.
type wikiNativeOperationRestriction struct {
	current *wikiNativeExecution
	pool    gorm.ConnPool
	active  atomic.Bool
}

type wikiNativeRestrictionCarrier struct {
	operation *wikiNativeOperationRestriction
	lease     *wikiNativeExecution
}

func (*wikiNativeRestrictionCarrier) Name() string { return wikiNativeCarrierKey }
func (*wikiNativeRestrictionCarrier) Initialize(*gorm.DB) error {
	// An inert per-session identity carrier, never registered/initialized.
	return errWikiNativeReadUnsupported
}

// Called only by unexported kernel/test scaffolding. It adds restrictions to
// an existing query without changing its proof/source guards. Never use Use,
// register callbacks, mutate a parent map, or return this handle publicly.
func wikiNativeRestrictQuery(query *gorm.DB, lease *wikiNativeExecution) (*gorm.DB, error) {
	if query == nil || query.Config == nil || query.Statement == nil || query.Statement.Context == nil {
		return nil, errWikiNativeReadUnsupported
	}
	ctx := query.Statement.Context
	if query.Error != nil {
		return nil, query.Error
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, present := query.Config.Plugins[wikiNativeCarrierKey]; present {
		return nil, errWikiNativeReadUnsupported
	}
	if query.Dialector == nil || query.Name() != "sqlite" || lease == nil || lease.operation != nil || !lease.active.Load() || lease.entered.Load() || !lease.recipe.valid() ||
		ctx.Value(wikiNativeOperationKey{}) != nil || ctx.Value(wikiNativeExecutionKey{}) != nil ||
		!wikiNativeSamePool(lease.pool, query.Statement.ConnPool) || !lease.authority.Matches(ctx) ||
		!wikiNativeSameDestination(lease.destination, lease.destination) ||
		!lease.installation.wikiNativeCallbackCodeReady(query) {
		return nil, errWikiNativeReadUnsupported
	}
	if _, tx := query.Statement.ConnPool.(gorm.TxCommitter); !tx {
		return nil, errWikiNativeReadUnsupported
	}
	op := &wikiNativeOperationRestriction{current: lease, pool: query.Statement.ConnPool}
	op.active.Store(true)
	lease.operation = op
	carrier := &wikiNativeRestrictionCarrier{operation: op, lease: lease}
	ctx = context.WithValue(context.WithValue(ctx, wikiNativeOperationKey{}, op), wikiNativeExecutionKey{}, lease)
	// Official Session owns its Config/Statement copies. Copy only the Plugins
	// MAP; preserve every existing boxed plugin object by identity. No mutex or
	// plugin object is copied, and the protected/root handle remains unmarked.
	scoped := query.Session(&gorm.Session{Context: ctx, Initialized: true})
	plugins := make(map[string]gorm.Plugin, len(query.Config.Plugins)+1)
	for name, plugin := range query.Config.Plugins {
		plugins[name] = plugin
	}
	plugins[wikiNativeCarrierKey] = carrier
	scoped.Config.Plugins = plugins
	// Additional deny-only enrollment evidence for the original query. NewDB
	// can lose Settings; the Config carrier remains the primary independent
	// binding. Never require this setting on a materialized hook clone.
	scoped.Statement.Settings.Store(wikiNativeCarrierPresenceKey{}, carrier)
	return scoped, nil
}

func wikiNativeCloseRestriction(lease *wikiNativeExecution) {
	if lease != nil {
		lease.active.Store(false)
		if lease.operation != nil {
			lease.operation.active.Store(false)
		}
	}
}

// Config map presence survives NewDB independently of Context.Value and
// Settings. Context.WithValue permits nil VALUES; an issued binding detects
// nil overlays of either/both partners. On truly unissued ordinary handles,
// absent vs arbitrary untyped-nil keys is indistinguishable and not claimed.
func wikiNativeRestrictionState(db *gorm.DB) (*wikiNativeExecution, bool, error) {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, true, errWikiNativeReadUnsupported
	}
	ctx := db.Statement.Context
	raw, present := db.Config.Plugins[wikiNativeCarrierKey]
	queryEnrollment, enrolled := db.Statement.Settings.Load(wikiNativeCarrierPresenceKey{})
	opValue, leaseValue := ctx.Value(wikiNativeOperationKey{}), ctx.Value(wikiNativeExecutionKey{})
	if !present && !enrolled && opValue == nil && leaseValue == nil {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	carrier, carrierOK := raw.(*wikiNativeRestrictionCarrier)
	op, opOK := opValue.(*wikiNativeOperationRestriction)
	lease, leaseOK := leaseValue.(*wikiNativeExecution)
	if !present || !carrierOK || carrier == nil || !opOK || op == nil || !leaseOK || lease == nil ||
		enrolled && queryEnrollment != carrier ||
		carrier.operation != op || carrier.lease != lease || op.current != lease || lease.operation != op ||
		!op.active.Load() || !lease.active.Load() || !wikiNativeSamePool(op.pool, db.Statement.ConnPool) ||
		!wikiNativeSamePool(lease.pool, db.Statement.ConnPool) || !lease.authority.Matches(ctx) {
		return nil, true, errWikiNativeReadUnsupported
	}
	return lease, true, nil
}
