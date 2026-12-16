package types

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type wikiNativeNilOverlay struct{ context.Context }

func (c wikiNativeNilOverlay) Value(key any) any {
	switch key.(type) {
	case wikiNativeOperationKey, wikiNativeExecutionKey:
		return nil
	}
	return c.Context.Value(key)
}

type wikiNativeForeignCarrier struct{}

func (*wikiNativeForeignCarrier) Name() string { return wikiNativeCarrierKey }
func (*wikiNativeForeignCarrier) Initialize(*gorm.DB) error {
	panic("carrier must not initialize any plugin")
}

func TestWikiNativeCarrierRejectsNilOverlaysAndMalformedPartnersBeforeDriver(t *testing.T) {
	for _, mode := range []string{"nil_execution", "nil_operation", "nil_both", "wrapper_nil_both", "typed_nil_execution", "typed_nil_operation", "wrong_execution", "wrong_operation", "missing_carrier", "missing_carrier_nil_contexts", "nil_carrier", "typed_nil_carrier", "foreign_carrier", "foreign_operation", "expired_operation", "expired_lease", "wrong_pool", "wrong_role", "wrong_enrollment"} {
		for _, terminal := range []string{"count", "find", "row", "rows", "raw_scan", "exec"} {
			t.Run(mode+"/"+terminal, func(t *testing.T) {
				_, tx, ctx, p := wikiNativeExecutionFixture(t)
				tx, driver := wikiNativeCountDriverCalls(tx)
				var pages []*WikiPage
				q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
				current := q.Statement.Context
				switch mode {
				case "nil_execution":
					current = context.WithValue(current, wikiNativeExecutionKey{}, nil)
				case "nil_operation":
					current = context.WithValue(current, wikiNativeOperationKey{}, nil)
				case "nil_both":
					current = context.WithValue(context.WithValue(current, wikiNativeOperationKey{}, nil), wikiNativeExecutionKey{}, nil)
				case "wrapper_nil_both":
					current = wikiNativeNilOverlay{Context: current}
				case "typed_nil_execution":
					current = context.WithValue(current, wikiNativeExecutionKey{}, (*wikiNativeExecution)(nil))
				case "typed_nil_operation":
					current = context.WithValue(current, wikiNativeOperationKey{}, (*wikiNativeOperationRestriction)(nil))
				case "wrong_execution":
					current = context.WithValue(current, wikiNativeExecutionKey{}, []int{1})
				case "wrong_operation":
					current = context.WithValue(current, wikiNativeOperationKey{}, false)
				case "missing_carrier":
					delete(q.Config.Plugins, wikiNativeCarrierKey)
				case "missing_carrier_nil_contexts":
					delete(q.Config.Plugins, wikiNativeCarrierKey)
					current = context.WithValue(context.WithValue(current, wikiNativeOperationKey{}, nil), wikiNativeExecutionKey{}, nil)
				case "nil_carrier":
					q.Config.Plugins[wikiNativeCarrierKey] = nil
				case "typed_nil_carrier":
					q.Config.Plugins[wikiNativeCarrierKey] = (*wikiNativeRestrictionCarrier)(nil)
				case "foreign_carrier":
					q.Config.Plugins[wikiNativeCarrierKey] = &wikiNativeForeignCarrier{}
				case "foreign_operation":
					current = context.WithValue(current, wikiNativeOperationKey{}, &wikiNativeOperationRestriction{})
				case "expired_operation":
					lease.operation.active.Store(false)
				case "expired_lease":
					wikiNativeCloseRestriction(lease)
				case "wrong_pool":
					lease.operation.pool = nil
				case "wrong_role":
					current = WithCaller(current, Caller{TenantID: 1, UserID: "reader", Role: TenantRoleAdmin})
				case "wrong_enrollment":
					q.Statement.Settings.Store(wikiNativeCarrierPresenceKey{}, &wikiNativeRestrictionCarrier{})
				}
				q = q.WithContext(current)
				switch terminal {
				case "count":
					var count int64
					require.ErrorIs(t, q.Count(&count).Error, errWikiNativeReadUnsupported)
				case "find":
					require.ErrorIs(t, q.Find(&pages).Error, errWikiNativeReadUnsupported)
				case "row":
					require.Nil(t, q.Row()) // unsupported nil Row must never be dereferenced
				case "rows":
					rows, err := q.Rows()
					require.ErrorIs(t, err, errWikiNativeReadUnsupported)
					require.Nil(t, rows)
				case "raw_scan":
					require.ErrorIs(t, q.Raw("SELECT * FROM wiki_pages").Scan(&pages).Error, errWikiNativeReadUnsupported)
				case "exec":
					require.ErrorIs(t, q.Exec("SELECT * FROM wiki_pages").Error, errWikiNativeReadUnsupported)
				}
				require.Zero(t, driver.calls.Load())
			})
		}
	}
}

func TestWikiNativeCarrierSurvivesNewDBWithoutMutatingProtectedConfig(t *testing.T) {
	db, tx, ctx, p := wikiNativeExecutionFixture(t)
	var pages []*WikiPage
	rootCount, protectedCount := len(db.Plugins), len(tx.Plugins)
	q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
	require.Len(t, q.Plugins, protectedCount+1)
	for name, plugin := range tx.Plugins {
		require.True(t, q.Plugins[name] == plugin, "preserve boxed plugin identity, not deep-copy opaque objects")
	}
	for _, original := range []*gorm.DB{db, tx} {
		_, present := original.Plugins[wikiNativeCarrierKey]
		require.False(t, present)
		require.Nil(t, original.Statement.Context.Value(wikiNativeOperationKey{}))
		require.Nil(t, original.Statement.Context.Value(wikiNativeExecutionKey{}))
	}
	q.Statement.Settings.Store(wikiNativeExecutionStampKey{}, wikiNativeExecutionStamp{lease: lease, stmt: q.Statement})
	q.Statement.CurDestIndex = 7
	materialized := q.Session(&gorm.Session{NewDB: true, Initialized: true})
	_, stamp := materialized.Statement.Settings.Load(wikiNativeExecutionStampKey{})
	require.False(t, stamp)
	require.Zero(t, materialized.Statement.CurDestIndex)
	got, marked, err := wikiNativeRestrictionState(materialized)
	require.NoError(t, err)
	require.True(t, marked)
	require.Same(t, lease, got, "Config carrier is independent of lost hook statement metadata")
	_, marked, err = wikiNativeRestrictionState(materialized.WithContext(context.WithValue(materialized.Statement.Context, wikiNativeExecutionKey{}, nil)))
	require.True(t, marked)
	require.ErrorIs(t, err, errWikiNativeReadUnsupported)
	delete(q.Plugins, wikiNativeCarrierKey)
	require.Len(t, db.Plugins, rootCount)
	require.Len(t, tx.Plugins, protectedCount)
	require.Same(t, p, db.Plugins[legacyReadGuardSetting])
	require.Same(t, p, tx.Plugins[legacyReadGuardSetting])
	require.True(t, p.wikiNativeCallbackCodeReady(db))
	wikiNativeCloseRestriction(lease)
	_, marked, err = wikiNativeRestrictionState(materialized)
	require.True(t, marked)
	require.ErrorIs(t, err, errWikiNativeReadUnsupported)
}

func TestWikiNativeCarrierOrdinaryNilValuesStayOrdinary(t *testing.T) {
	_, tx, ctx, p := wikiNativeExecutionFixture(t)
	// WithValue forbids a nil KEY, but permits nil VALUES. No carrier means
	// these values are indistinguishable from absent keys; claim no introspection.
	ctx = context.WithValue(context.WithValue(ctx, wikiNativeOperationKey{}, nil), wikiNativeExecutionKey{}, nil)
	q := tx.WithContext(ctx)
	lease, marked, err := wikiNativeRestrictionState(q)
	require.NoError(t, err)
	require.Nil(t, lease)
	require.False(t, marked)
	require.NoError(t, p.wikiNativeLegacyGate(q), "ordinary source/lifecycle guards still execute independently")
	ctx = context.WithValue(ctx, wikiNativeOperationKey{}, false)
	_, marked, err = wikiNativeRestrictionState(tx.WithContext(ctx))
	require.True(t, marked)
	require.ErrorIs(t, err, errWikiNativeReadUnsupported, "orphan nonnil operation is never ordinary")
}

func TestWikiNativeCarrierRecordsActualQueryAndKeepsLegacyDenial(t *testing.T) {
	for _, kind := range []wikiNativeReadKind{wikiNativeCount, wikiNativeFind} {
		t.Run(map[wikiNativeReadKind]string{wikiNativeCount: "count", wikiNativeFind: "find"}[kind], func(t *testing.T) {
			_, tx, ctx, p := wikiNativeExecutionFixture(t)
			tx, driver := wikiNativeCountDriverCalls(tx)
			var lease *wikiNativeExecution
			var pages []*WikiPage
			var count int64
			var destination any = &pages
			r := wikiNativeReadRecipe{kind: kind, tenant: 1, kb: "kb"}
			if kind == wikiNativeCount {
				destination = &count
			} else {
				r.limit = 10
			}
			denied := errors.New("carrier adds no source permission")
			called := false
			ctx = WithWikiVerifiedReadGuard(ctx, "kb", func(current *gorm.DB, _, _ string, _ *WikiPage) error {
				called = true
				require.Same(t, current.Statement, lease.statement.Load())
				require.Same(t, destination, current.Statement.Dest)
				require.Same(t, lease, lease.operation.current)
				return denied
			})
			var q *gorm.DB
			q, lease = wikiNativeTestExecution(t, tx, ctx, p, r, destination)
			if kind == wikiNativeCount {
				require.ErrorIs(t, q.Count(&count).Error, denied)
			} else {
				require.ErrorIs(t, q.Find(&pages).Error, denied)
			}
			require.True(t, called)
			require.Zero(t, driver.calls.Load())
		})
	}
}
