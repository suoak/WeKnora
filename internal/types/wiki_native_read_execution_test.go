package types

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func wikiNativeExecutionFixture(t *testing.T) (*gorm.DB, *gorm.DB, context.Context, *legacyReadGuardPlugin) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "execution.db")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	db = EnableLegacyReadGuards(db)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { require.NoError(t, tx.Rollback().Error) })
	ctx := WithPrincipal(WithCaller(context.Background(), Caller{TenantID: 1, UserID: "reader", Role: TenantRoleViewer}), Principal{Type: PrincipalWebUser, ID: "reader"})
	return db, tx, ctx, db.Config.Plugins[legacyReadGuardSetting].(*legacyReadGuardPlugin)
}

func wikiNativeTestExecution(t *testing.T, tx *gorm.DB, ctx context.Context, p *legacyReadGuardPlugin, r wikiNativeReadRecipe, dest any) (*gorm.DB, *wikiNativeExecution) {
	t.Helper()
	authority, err := CaptureWikiReadAuthority(ctx, nil)
	require.NoError(t, err)
	lease := &wikiNativeExecution{installation: p, pool: tx.Statement.ConnPool, authority: authority, recipe: r, destination: dest}
	lease.active.Store(true)
	t.Cleanup(func() { wikiNativeCloseRestriction(lease) })
	q, err := r.build(tx.Session(&gorm.Session{NewDB: true}).WithContext(ctx))
	require.NoError(t, err)
	q, err = wikiNativeRestrictQuery(q, lease)
	require.NoError(t, err)
	return q, lease
}

func TestWikiNativeClosedExecutionRunsBeforeLegacyAndNeverGrants(t *testing.T) {
	for _, kind := range []wikiNativeReadKind{wikiNativeGetID, wikiNativeGetSlug, wikiNativeCount, wikiNativeFind} {
		t.Run(map[wikiNativeReadKind]string{wikiNativeGetID: "id", wikiNativeGetSlug: "slug", wikiNativeCount: "count", wikiNativeFind: "find"}[kind], func(t *testing.T) {
			_, tx, ctx, p := wikiNativeExecutionFixture(t)
			denied := errors.New("original source guard still denies")
			calls := 0
			ctx = WithWikiVerifiedReadGuard(ctx, "kb", func(*gorm.DB, string, string, *WikiPage) error {
				calls++
				return denied // never invent a positive source proof in this test
			})
			r := wikiNativeReadRecipe{kind: kind, tenant: 1, kb: "kb"}
			switch kind {
			case wikiNativeGetID:
				r.id = "page"
			case wikiNativeGetSlug:
				r.slug = "concept/page"
			case wikiNativeFind:
				r.limit = 10
			}
			var pages []*WikiPage
			var count int64
			var dest any = &pages
			if kind == wikiNativeCount {
				dest = &count
			}
			q, lease := wikiNativeTestExecution(t, tx, ctx, p, r, dest)
			if kind == wikiNativeCount {
				require.ErrorIs(t, q.Count(&count).Error, denied)
			} else {
				require.ErrorIs(t, q.Find(&pages).Error, denied)
			}
			require.True(t, lease.entered.Load(), "actual callback accepted only the closed grammar")
			require.Equal(t, 1, calls, "legacy guard remains mandatory after the execution stamp")
			require.Empty(t, pages)
			require.Zero(t, count)
		})
	}
}

func TestWikiNativeClosedExecutionRefusesBeforeSQL(t *testing.T) {
	for _, mode := range []string{"expired", "replay", "wrong_pool", "wrong_destination", "changed_role", "scope_or", "scope_alias", "prebuilt_sql", "skip_hooks", "removed_query_gate", "replaced_query_gate", "removed_row_gate", "replaced_legacy", "foreign_legacy_closure", "foreign_gate_closure", "foreign_installation", "cancel", "raw", "rows"} {
		t.Run(mode, func(t *testing.T) {
			db, tx, ctx, p := wikiNativeExecutionFixture(t)
			var pages []*WikiPage
			q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
			switch mode {
			case "expired":
				lease.active.Store(false)
			case "replay":
				lease.entered.Store(true)
			case "wrong_pool":
				lease.pool = db.Statement.ConnPool
			case "wrong_destination":
				lease.destination = []string{"not a comparable destination"}
			case "changed_role":
				q = q.WithContext(WithCaller(q.Statement.Context, Caller{TenantID: 1, UserID: "reader", Role: TenantRoleAdmin}))
			case "scope_or":
				q = q.Scopes(func(work *gorm.DB) *gorm.DB { return work.Or("1=1") })
			case "scope_alias":
				q = q.Scopes(func(work *gorm.DB) *gorm.DB { return work.Table("wiki_pages AS other") })
			case "prebuilt_sql":
				q.Statement.SQL.WriteString("SELECT * FROM knowledges")
			case "skip_hooks":
				q = q.Session(&gorm.Session{SkipHooks: true})
			case "removed_query_gate":
				require.NoError(t, db.Callback().Query().Remove(wikiNativeExecutionGateName))
			case "replaced_query_gate":
				require.NoError(t, db.Callback().Query().Replace(wikiNativeExecutionGateName, func(*gorm.DB) {}))
			case "removed_row_gate":
				require.NoError(t, db.Callback().Row().Remove(wikiNativeExecutionGateName))
			case "replaced_legacy":
				require.NoError(t, db.Callback().Query().Replace(legacyReadGuardSetting, func(*gorm.DB) {}))
			case "foreign_legacy_closure", "foreign_gate_closure":
				_, _, _, foreign := wikiNativeExecutionFixture(t)
				if mode == "foreign_legacy_closure" {
					require.NoError(t, db.Callback().Query().Replace(legacyReadGuardSetting, foreign.filter))
				} else {
					require.NoError(t, db.Callback().Query().Replace(wikiNativeExecutionGateName, foreign.nativeQuery))
				}
			case "foreign_installation":
				lease.installation = &legacyReadGuardPlugin{}
			case "cancel":
				canceled, cancel := context.WithCancel(q.Statement.Context)
				cancel()
				q = q.WithContext(canceled)
			case "raw":
				q = q.Exec("SELECT * FROM knowledges")
				require.ErrorIs(t, q.Error, errWikiNativeReadUnsupported)
				return
			case "rows":
				rows, err := q.Rows()
				require.ErrorIs(t, err, errWikiNativeReadUnsupported)
				require.Nil(t, rows, "caller handles the error; no nil Row().Scan dereference")
				return
			}
			err := q.Find(&pages).Error
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, errWikiNativeReadUnsupported)
			}
			require.Empty(t, pages)
		})
	}
}
