package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	pgdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const lexicalScalarTestMaxConnections = 16

func lexicalScalarTestDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	conn, mock, err := sqlmock.New()
	require.NoError(t, err)
	// Keep every concurrent test connection idle until cleanup. sqlmock shares
	// its expectation queue across connections, but expects one driver Close
	// per connection; the default two-idle pool otherwise closes them mid-test.
	conn.SetMaxOpenConns(lexicalScalarTestMaxConnections)
	conn.SetMaxIdleConns(lexicalScalarTestMaxConnections)
	t.Cleanup(func() {
		for range conn.Stats().OpenConnections {
			mock.ExpectClose()
		}
		require.NoError(t, conn.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	db, err := gorm.Open(
		pgdriver.New(pgdriver.Config{Conn: conn}),
		&gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard},
	)
	require.NoError(t, err)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	return db, mock
}

func lexicalScalarTestContext(user string) context.Context {
	ctx := types.WithExecutionTenant(context.Background(), 1)
	if user == "" {
		return ctx
	}
	ctx = context.WithValue(ctx, types.UserIDContextKey, user)
	ctx = types.WithCaller(ctx, types.Caller{UserID: user, TenantID: 1, Role: types.TenantRoleViewer})
	return types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user})
}

// Test copy of the original q is intentional: it is an independent oracle for
// the callbacks' complete SQL and Vars, not a new security predicate builder.
func lexicalScalarOldLookup(db *gorm.DB, ctx context.Context, tenant uint64, params types.RetrieveParams) *gorm.DB {
	q := db.WithContext(ctx).Table("embeddings AS e").
		Where("e.knowledge_base_id IN ?", params.KnowledgeBaseIDs).
		Where("EXISTS(SELECT 1 FROM knowledge_bases kb WHERE kb.id=e.knowledge_base_id "+
			"AND kb.tenant_id=? AND kb.deleted_at IS NULL)", tenant)
	if len(params.KnowledgeIDs) > 0 {
		q = q.Where("e.knowledge_id IN ?", params.KnowledgeIDs)
	}
	return q
}

func lexicalScalarDryQuery(t *testing.T, q *gorm.DB) *gorm.DB {
	t.Helper()
	outer, err := portalLexicalScalarQuery(q)
	require.NoError(t, err)
	var output []portalLexicalScalarResult
	statement := outer.Session(&gorm.Session{DryRun: true, Logger: logger.Discard}).Find(&output)
	require.NoError(t, statement.Error)
	return statement
}

func lexicalScalarDriverArgs(vars []interface{}) []driver.Value {
	args := make([]driver.Value, len(vars))
	for i, value := range vars {
		args[i] = value
	}
	return args
}

func TestPortalLexicalScalarPreservesExactInnerCallbacksSQLAndVars(t *testing.T) {
	db, mock := lexicalScalarTestDB(t)
	for _, user := range []string{"", "owner-a", "other-owner"} {
		for _, tenant := range []uint64{1, 2} {
			for _, docs := range [][]string{nil, {"doc"}, {"doc' OR 1=1 --", "other"}} {
				ctx := lexicalScalarTestContext(user)
				params := types.RetrieveParams{KnowledgeBaseIDs: []string{"public", "private-a"}, KnowledgeIDs: docs}
				var ids []int64
				old := lexicalScalarOldLookup(db, ctx, tenant, params).Session(&gorm.Session{DryRun: true}).
					Limit(maxPortalLexicalCandidateIDs+1).Pluck("e.id", &ids)
				require.NoError(t, old.Error)
				q := lexicalScalarOldLookup(db, ctx, tenant, params)
				outer, err := portalLexicalScalarQuery(q)
				require.NoError(t, err)
				inner, ok := outer.Statement.TableExpr.Vars[0].(*gorm.DB)
				require.True(t, ok)
				require.Equal(t, old.Statement.SQL.String(), inner.Statement.SQL.String())
				require.Equal(t, old.Statement.Vars, inner.Statement.Vars)
				require.Contains(t, inner.Statement.SQL.String(), "NOT EXISTS (SELECT 1 FROM feishu_private_kbs fp")
				require.Contains(t, inner.Statement.Vars, user, "the original private-owner identity bind survives")
				require.NotContains(t, inner.Statement.SQL.String(), "ORDER BY", "no sort before the bounded LIMIT")
				var result []portalLexicalScalarResult
				built := outer.Session(&gorm.Session{DryRun: true}).Find(&result)
				require.NoError(t, built.Error)
				require.Contains(
					t,
					built.Statement.SQL.String(),
					"FROM ("+old.Statement.SQL.String()+") AS portal_lexical_ids",
				)
				require.Equal(
					t,
					old.Statement.Vars,
					built.Statement.Vars,
					"aggregate adds no scope/identity parameters",
				)
				require.Empty(
					t,
					q.Statement.SQL.String(),
					"preparing one lookup must not freeze/cache the caller builder",
				)
			}
		}
	}
	require.NoError(t, mock.ExpectationsWereMet(), "DryRun must not execute a metadata query")
}

func TestPortalLexicalScalarReturnsSameCompleteSetEmptyAndOverflowDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int64
		array    any
		want     string
		overflow bool
	}{
		{"empty", 0, nil, "needle AND FALSE", false},
		{"signed", 5, "{-9223372036854775808,-10,0,10,9223372036854775807}", "needle AND id @@@", false},
		{"overflow", maxPortalLexicalCandidateIDs + 1, nil, "needle AND knowledge_base_id IN", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := lexicalScalarTestDB(t)
			observer := NewPortalLexicalScalarObserver()
			ctx := WithPortalLexicalScalarTransport(lexicalScalarTestContext("owner-a"), observer)
			params := types.RetrieveParams{KnowledgeBaseIDs: []string{"kb"}}
			built := lexicalScalarDryQuery(t, lexicalScalarOldLookup(db, ctx, 1, params))
			mock.ExpectQuery(regexp.QuoteMeta(built.Statement.SQL.String())).
				WithArgs(lexicalScalarDriverArgs(built.Statement.Vars)...).
				WillReturnRows(sqlmock.NewRows([]string{"id_count", "ids_text"}).AddRow(tc.count, tc.array))
			r := &pgRepository{db: db}
			where, vars, err := r.portalLexicalSearchScope(ctx, 1, "needle", []interface{}{"existing-bind"}, params)
			require.NoError(t, err)
			require.Contains(t, where, tc.want)
			if tc.array != nil {
				require.Equal(t, tc.array, vars[1])
			}
			observation := observer.Snapshot()
			require.EqualValues(t, 1, observation.Attempts)
			require.EqualValues(t, tc.count, observation.MaterializedIDs)
			if tc.overflow {
				require.EqualValues(t, 1, observation.Overflows)
				require.NotContains(t, where, "term_set")
			}
			if tc.array != nil {
				require.EqualValues(t, len(tc.array.(string)), observation.ScalarBytes)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPortalLexicalScalarErrorsNeverDowngradeToOldLookup(t *testing.T) {
	for _, mode := range []string{"sql-error", "missing-row", "invalid-count", "invalid-scalar"} {
		t.Run(mode, func(t *testing.T) {
			db, mock := lexicalScalarTestDB(t)
			observer := NewPortalLexicalScalarObserver()
			ctx := WithPortalLexicalScalarTransport(context.Background(), observer)
			params := types.RetrieveParams{KnowledgeBaseIDs: []string{"kb"}}
			built := lexicalScalarDryQuery(t, lexicalScalarOldLookup(db, ctx, 1, params))
			expected := mock.ExpectQuery(regexp.QuoteMeta(built.Statement.SQL.String())).
				WithArgs(lexicalScalarDriverArgs(built.Statement.Vars)...)
			sentinel := errors.New("synthetic aggregate error")
			switch mode {
			case "sql-error":
				expected.WillReturnError(sentinel)
			case "missing-row":
				expected.WillReturnRows(sqlmock.NewRows([]string{"id_count", "ids_text"}))
			case "invalid-count":
				expected.WillReturnRows(sqlmock.NewRows([]string{"id_count", "ids_text"}).AddRow(-1, nil))
			case "invalid-scalar":
				expected.WillReturnRows(sqlmock.NewRows([]string{"id_count", "ids_text"}).AddRow(1, nil))
			}
			where, vars, err := (&pgRepository{db: db}).portalLexicalSearchScope(ctx, 1, "needle", nil, params)
			require.Error(t, err)
			if mode == "sql-error" {
				require.ErrorIs(t, err, sentinel)
			}
			require.Empty(t, where)
			require.Nil(t, vars)
			require.EqualValues(t, 1, observer.Snapshot().Failures)
			require.NoError(t, mock.ExpectationsWereMet(), "no fallback Pluck may execute after aggregate failure")
		})
	}
}

func TestPortalLexicalScalarCallbackFailureDoesNotQueryOrFallback(t *testing.T) {
	db, mock := lexicalScalarTestDB(t)
	sentinel := errors.New("synthetic Query callback rejection")
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("scalar-deny", func(tx *gorm.DB) {
		if tx.Statement.Table == "e" {
			_ = tx.AddError(sentinel)
		}
	}))
	observer := NewPortalLexicalScalarObserver()
	ctx := WithPortalLexicalScalarTransport(context.Background(), observer)
	where, vars, err := (&pgRepository{db: db}).portalLexicalSearchScope(
		ctx,
		1,
		"needle",
		nil,
		types.RetrieveParams{KnowledgeBaseIDs: []string{"kb"}},
	)
	require.ErrorIs(t, err, sentinel)
	require.Empty(t, where)
	require.Nil(t, vars)
	require.EqualValues(t, 1, observer.Snapshot().Failures)
	require.NoError(t, mock.ExpectationsWereMet())
}

type lexicalScalarOtherDialect struct{ gorm.Dialector }

func (lexicalScalarOtherDialect) Name() string { return "non-postgres-test" }

func TestPortalLexicalScalarDefaultAndNonPostgresKeepOldQuery(t *testing.T) {
	for _, mode := range []string{"default", "nil-observer", "non-postgres"} {
		t.Run(mode, func(t *testing.T) {
			db, mock := lexicalScalarTestDB(t)
			observer := NewPortalLexicalScalarObserver()
			ctx := context.Background()
			if mode == "nil-observer" {
				ctx = WithPortalLexicalScalarTransport(ctx, nil)
			}
			if mode == "non-postgres" {
				ctx = WithPortalLexicalScalarTransport(ctx, observer)
				db.Config.Dialector = lexicalScalarOtherDialect{db.Config.Dialector}
			}
			params := types.RetrieveParams{KnowledgeBaseIDs: []string{"kb"}}
			var unused []int64
			old := lexicalScalarOldLookup(
				db,
				ctx,
				1,
				params,
			).Session(&gorm.Session{DryRun: true}).
				Limit(maxPortalLexicalCandidateIDs+1).
				Pluck("e.id", &unused)
			mock.ExpectQuery(regexp.QuoteMeta(old.Statement.SQL.String())).
				WithArgs(lexicalScalarDriverArgs(old.Statement.Vars)...).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(2).AddRow(1))
			_, vars, err := (&pgRepository{db: db}).portalLexicalSearchScope(ctx, 1, "needle", nil, params)
			require.NoError(t, err)
			require.Equal(t, "{1,2}", vars[0])
			require.EqualValues(t, 0, observer.Snapshot().Attempts)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPortalLexicalScalarObserverIsNumericAndConcurrent(t *testing.T) {
	db, mock := lexicalScalarTestDB(t)
	mock.MatchExpectationsInOrder(false)
	observer := NewPortalLexicalScalarObserver()
	ctx := WithPortalLexicalScalarTransport(context.Background(), observer)
	params := types.RetrieveParams{KnowledgeBaseIDs: []string{"kb"}}
	built := lexicalScalarDryQuery(t, lexicalScalarOldLookup(db, ctx, 1, params))
	const workers = lexicalScalarTestMaxConnections
	for range workers {
		mock.ExpectQuery(regexp.QuoteMeta(built.Statement.SQL.String())).
			WithArgs(lexicalScalarDriverArgs(built.Statement.Vars)...).
			WillReturnRows(sqlmock.NewRows([]string{"id_count", "ids_text"}).AddRow(2, "{1,2}"))
	}
	var group sync.WaitGroup
	type result struct {
		where string
		vars  []interface{}
		err   error
	}
	results := make(chan result, workers)
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			where, vars, err := (&pgRepository{db: db}).portalLexicalSearchScope(ctx, 1, "needle", nil, params)
			results <- result{where, vars, err}
		}()
	}
	group.Wait()
	close(results)
	for output := range results {
		require.NoError(t, output.err)
		require.Contains(t, output.where, "term_set")
		require.Equal(t, []interface{}{"{1,2}"}, output.vars)
	}
	value := observer.Snapshot()
	require.EqualValues(t, workers, value.Attempts)
	require.EqualValues(t, workers, value.Successes)
	require.EqualValues(t, workers*2, value.MaterializedIDs)
	require.EqualValues(t, workers*len("{1,2}"), value.ScalarBytes)
	require.EqualValues(t, 2, value.MaxMaterializedIDs)
	require.Zero(t, value.Failures)
	require.NoError(t, mock.ExpectationsWereMet())
}
