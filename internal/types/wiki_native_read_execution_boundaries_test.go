package types

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type wikiNativeCountedTx struct {
	gorm.ConnPool
	gorm.TxCommitter
	calls atomic.Int64
}

func (p *wikiNativeCountedTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	p.calls.Add(1)
	return p.ConnPool.PrepareContext(ctx, query)
}

func (p *wikiNativeCountedTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p.calls.Add(1)
	return p.ConnPool.ExecContext(ctx, query, args...)
}

func (p *wikiNativeCountedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.calls.Add(1)
	return p.ConnPool.QueryContext(ctx, query, args...)
}

func (p *wikiNativeCountedTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.calls.Add(1)
	return p.ConnPool.QueryRowContext(ctx, query, args...)
}

func wikiNativeCountDriverCalls(tx *gorm.DB) (*gorm.DB, *wikiNativeCountedTx) {
	pool := &wikiNativeCountedTx{ConnPool: tx.Statement.ConnPool, TxCommitter: tx.Statement.ConnPool.(gorm.TxCommitter)}
	work := tx.Session(&gorm.Session{Initialized: true})
	work.Statement.ConnPool = pool
	return work, pool
}

func TestWikiNativeMalformedMarkersAndUnsupportedTerminalsNeverReachDriver(t *testing.T) {
	for _, marker := range []string{"wrong_type", "typed_nil", "noncomparable", "expired"} {
		for _, terminal := range []string{"find", "count", "row", "rows", "raw_scan", "exec"} {
			t.Run(marker+"/"+terminal, func(t *testing.T) {
				_, tx, ctx, p := wikiNativeExecutionFixture(t)
				tx, driver := wikiNativeCountDriverCalls(tx)
				var pages []*WikiPage
				q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
				var value any = lease
				switch marker {
				case "wrong_type":
					value = false
				case "typed_nil":
					value = (*wikiNativeExecution)(nil)
				case "noncomparable":
					value = []string{"unsupported"}
				case "expired":
					lease.active.Store(false)
				}
				q = q.WithContext(context.WithValue(ctx, wikiNativeExecutionKey{}, value))
				switch terminal {
				case "find":
					require.ErrorIs(t, q.Find(&pages).Error, errWikiNativeReadUnsupported)
				case "count":
					var count int64
					require.ErrorIs(t, q.Count(&count).Error, errWikiNativeReadUnsupported)
				case "row":
					// Pinned GORM Row() loses the error channel and returns nil.
					// It is unsupported, never exposed by a closed API, and MUST
					// NOT be dereferenced with Row().Scan(...).
					require.Nil(t, q.Row())
				case "rows":
					rows, err := q.Rows()
					require.ErrorIs(t, err, errWikiNativeReadUnsupported)
					require.Nil(t, rows)
				case "raw_scan":
					require.ErrorIs(t, q.Raw("SELECT * FROM wiki_pages").Scan(&pages).Error, errWikiNativeReadUnsupported)
				case "exec":
					require.ErrorIs(t, q.Exec("SELECT * FROM wiki_pages").Error, errWikiNativeReadUnsupported)
				}
				require.Zero(t, driver.calls.Load(), "refusal occurs before driver I/O, not a missing-table error")
				require.Empty(t, pages)
			})
		}
	}
}

func TestWikiNativeCallbackCodeReadinessIsNotClosureIdentity(t *testing.T) {
	for _, mode := range []string{"query", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			db, tx, ctx, p := wikiNativeExecutionFixture(t)
			tx, driver := wikiNativeCountDriverCalls(tx)
			_, _, _, foreign := wikiNativeExecutionFixture(t)
			var pages []*WikiPage
			q, _ := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
			if mode == "query" {
				require.True(t, wikiNativeSameCallbackCode(p.nativeQuery, foreign.nativeQuery))
				require.NoError(t, db.Callback().Query().Replace(wikiNativeExecutionGateName, foreign.nativeQuery))
			} else {
				require.True(t, wikiNativeSameCallbackCode(p.filter, foreign.filter))
				require.NoError(t, db.Callback().Query().Replace(legacyReadGuardSetting, foreign.filter))
			}
			require.True(t, p.wikiNativeCallbackCodeReady(db), "same-code foreign closures pass CODE-only readiness")
			require.ErrorIs(t, q.Find(&pages).Error, errWikiNativeReadUnsupported,
				"the actual foreign captured installation rejects the lease; code readiness did not identify the closure")
			require.Zero(t, driver.calls.Load())
		})
	}
}

func TestWikiNativeExecutionRejectsLateClauseBuilderSurfaces(t *testing.T) {
	for _, mode := range []string{"builder", "before", "after_name", "after", "config_builder", "build_order"} {
		t.Run(mode, func(t *testing.T) {
			_, tx, ctx, p := wikiNativeExecutionFixture(t)
			tx, driver := wikiNativeCountDriverCalls(tx)
			var pages []*WikiPage
			q, _ := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
			q = q.Scopes(func(work *gorm.DB) *gorm.DB {
				current := work.Statement.Clauses["WHERE"]
				switch mode {
				case "builder":
					current.Builder = func(clause.Clause, clause.Builder) { t.Error("custom builder executed") }
				case "before":
					current.BeforeExpression = clause.Expr{SQL: "unsupported"}
				case "after_name":
					current.AfterNameExpression = clause.Expr{SQL: "unsupported"}
				case "after":
					current.AfterExpression = clause.Expr{SQL: "unsupported"}
				case "config_builder":
					work.Config.ClauseBuilders["WHERE"] = func(clause.Clause, clause.Builder) { t.Error("custom dialect builder executed") }
				case "build_order":
					work.Statement.BuildClauses = []string{"SELECT", "FROM", "LIMIT"}
				}
				work.Statement.Clauses["WHERE"] = current
				return work
			})
			require.ErrorIs(t, q.Find(&pages).Error, errWikiNativeReadUnsupported)
			require.Zero(t, driver.calls.Load())
		})
	}
}

func TestWikiNativeExecutionReusedAndConcurrentLeaseNeverRepeats(t *testing.T) {
	for _, mode := range []string{"sequential", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			_, tx, ctx, p := wikiNativeExecutionFixture(t)
			tx, driver := wikiNativeCountDriverCalls(tx)
			denied := errors.New("original source still denies")
			var calls atomic.Int64
			ctx = WithWikiVerifiedReadGuard(ctx, "kb", func(*gorm.DB, string, string, *WikiPage) error {
				calls.Add(1)
				return denied
			})
			var pages []*WikiPage
			r := wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}
			first, lease := wikiNativeTestExecution(t, tx, ctx, p, r, &pages)
			second, err := r.build(tx.Session(&gorm.Session{NewDB: true}).WithContext(first.Statement.Context))
			require.NoError(t, err)
			results := make(chan error, 2)
			if mode == "concurrent" {
				start := make(chan struct{})
				go func() { <-start; results <- first.Find(&pages).Error }()
				go func() { <-start; results <- second.Find(&pages).Error }()
				close(start)
			} else {
				results <- first.Find(&pages).Error
				results <- second.Find(&pages).Error
			}
			a, b := <-results, <-results
			require.True(t, errors.Is(a, denied) && errors.Is(b, errWikiNativeReadUnsupported) ||
				errors.Is(b, denied) && errors.Is(a, errWikiNativeReadUnsupported))
			require.EqualValues(t, 1, calls.Load())
			require.True(t, lease.entered.Load())
			lease.active.Store(false)
			retained, err := r.build(tx.Session(&gorm.Session{NewDB: true}).WithContext(first.Statement.Context))
			require.NoError(t, err)
			require.ErrorIs(t, retained.Find(&pages).Error, errWikiNativeReadUnsupported)
			require.Zero(t, driver.calls.Load())
		})
	}
}

func TestWikiNativeExecutionRejectsInvalidHandlesWithoutPanic(t *testing.T) {
	_, tx, ctx, p := wikiNativeExecutionFixture(t)
	tx, driver := wikiNativeCountDriverCalls(tx)
	var pages []*WikiPage
	q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
	var typedNil *sql.Tx
	require.False(t, wikiNativeSamePool(typedNil, typedNil), "equal typed-nil interfaces are not a real transaction")
	require.ErrorIs(t, p.wikiNativeValidateLease(nil, lease), errWikiNativeReadUnsupported)
	q.Statement.Context = nil
	require.NotPanics(t, func() { p.nativeQuery(q) })
	require.ErrorIs(t, q.Error, errWikiNativeReadUnsupported)
	require.ErrorIs(t, p.wikiNativeLegacyGate(q), errWikiNativeReadUnsupported)
	require.Zero(t, driver.calls.Load())
}

func TestWikiNativeExecutionPrecedesAdditionalPolicyFilters(t *testing.T) {
	for _, terminal := range []string{"query", "row", "raw"} {
		t.Run(terminal, func(t *testing.T) {
			db, tx, ctx, p := wikiNativeExecutionFixture(t)
			tx, driver := wikiNativeCountDriverCalls(tx)
			denied := errors.New("unchanged original source denial")
			ctx = WithWikiVerifiedReadGuard(ctx, "kb", func(*gorm.DB, string, string, *WikiPage) error { return denied })
			var pages []*WikiPage
			q, lease := wikiNativeTestExecution(t, tx, ctx, p, wikiNativeReadRecipe{kind: wikiNativeFind, tenant: 1, kb: "kb", limit: 10}, &pages)
			called := false
			observe := func(current *gorm.DB) {
				called = true
				if terminal == "query" {
					value, present := current.Statement.Settings.Load(wikiNativeExecutionStampKey{})
					require.True(t, present, "the closed shape gate precedes this normal policy filter")
					stamp, ok := value.(wikiNativeExecutionStamp)
					require.True(t, ok)
					require.Same(t, lease, stamp.lease)
					require.Same(t, current.Statement, stamp.stmt)
				} else {
					require.ErrorIs(t, current.Error, errWikiNativeReadUnsupported, "unsupported terminal already refused")
				}
			}
			switch terminal {
			case "query":
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:native_extra_policy", observe))
				require.ErrorIs(t, q.Find(&pages).Error, denied)
			case "row":
				require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:native_extra_policy", observe))
				rows, err := q.Rows()
				require.ErrorIs(t, err, errWikiNativeReadUnsupported)
				require.Nil(t, rows)
			case "raw":
				require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:native_extra_policy", observe))
				require.ErrorIs(t, q.Exec("SELECT * FROM wiki_pages").Error, errWikiNativeReadUnsupported)
			}
			require.True(t, called)
			require.Zero(t, driver.calls.Load())
		})
	}
}
