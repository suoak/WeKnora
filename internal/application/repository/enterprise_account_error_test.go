package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEnterpriseAccountDependencyErrorsRemainOperational(t *testing.T) {
	for _, mode := range []string{"query", "row_dependency", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := fixture.New(t)
			ctx := fixture.Key("A", 1, 1, true)
			failure := errors.New("synthetic account query dependency unavailable")
			querySeen, rowSeen := false, false
			require.NoError(t, f.DB.Callback().Row().Before("gorm:row").Register("test:account_row_dependency", func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "account_row_dependency_probe") {
					rowSeen = true
					_ = tx.AddError(failure)
				}
			}))
			require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("test:account_dependency", func(tx *gorm.DB) {
				if tx.Statement.Table != "users" {
					return
				}
				querySeen = true
				if mode == "query" {
					_ = tx.AddError(failure)
				}
				if mode == "row_dependency" {
					// The production account Count uses Query. Exercise an actual
					// Row failure as its dependency, without claiming Count is Row.
					clean := tx.Session(&gorm.Session{NewDB: true, Context: tx.Statement.Context, Initialized: true}).Session(&gorm.Session{})
					var value int
					_ = tx.AddError(clean.Raw("SELECT 1 AS account_row_dependency_probe").Scan(&value).Error)
				}
			}))
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			active, err := (&repository.KnowHubPersonalUserVerifier{DB: f.DB}).IsEnterpriseEmployee(ctx, "A")
			require.False(t, active)
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, failure)
				require.True(t, querySeen)
			}
			require.Equal(t, mode == "row_dependency", rowSeen)
		})
	}
}

func TestEnterpriseAccountEligibilityAndInactiveResultsUnchanged(t *testing.T) {
	f := fixture.New(t)
	verifier := &repository.KnowHubPersonalUserVerifier{DB: f.DB}
	ctx := fixture.Key("A", 1, 1, true)
	active, err := verifier.IsEnterpriseEmployee(ctx, "A")
	require.NoError(t, err)
	require.True(t, active)
	for _, changed := range []context.Context{
		fixture.Web("A", 1),
		types.WithPrincipal(ctx, types.Principal{Type: "system", ID: "A"}),
		types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "B", Role: types.TenantRoleAdmin}),
		types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 0, ScopeType: types.APIKeyScopeUserMCP}),
		types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1, ScopeType: types.APIKeyScopePlatform}),
		types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, FullAccess: true}),
	} {
		active, err := verifier.IsEnterpriseEmployee(changed, "A")
		require.False(t, active)
		require.ErrorIs(t, err, access.ErrForbidden)
	}
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
	active, err = verifier.IsEnterpriseEmployee(ctx, "A")
	require.False(t, active)
	require.NoError(t, err, "legitimate inactive account remains a false result, not a dependency error")
	active, err = verifier.IsEnterpriseEmployee(fixture.Key("missing-account", 1, 1, true), "missing-account")
	require.False(t, active)
	require.NoError(t, err)
}

func TestEnterpriseAccountEmptyFactsAndFailuresDoNotBecomeCachedGrants(t *testing.T) {
	f := fixture.New(t)
	verifier := &repository.KnowHubPersonalUserVerifier{DB: f.DB}
	ctx := access.WithPortalSnapshotReads(access.WithPortalReadFactReuse(fixture.Key("A", 1, 1, true)))
	queries, failing := 0, false
	failure := errors.New("synthetic uncached account dependency")
	require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("test:account_fact_error", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			queries++
			if failing {
				_ = tx.AddError(failure)
			}
		}
	}))
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
	for range 2 {
		active, err := verifier.IsEnterpriseEmployee(ctx, "A")
		require.NoError(t, err)
		require.False(t, active)
	}
	require.Equal(t, 2, queries, "empty/inactive results are not kept as cached facts")
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=true WHERE id='A'").Error)
	failing = true
	active, err := verifier.IsEnterpriseEmployee(ctx, "A")
	require.False(t, active)
	require.ErrorIs(t, err, failure)
	failing = false
	active, err = verifier.IsEnterpriseEmployee(ctx, "A")
	require.NoError(t, err)
	require.True(t, active, "failure was not cached")
	require.Equal(t, 4, queries)
	failing = true
	active, err = verifier.IsEnterpriseEmployee(access.WithoutPortalSnapshotReads(ctx), "A")
	require.False(t, active)
	require.ErrorIs(t, err, failure, "fresh output boundary cannot reuse the preceding positive account fact")
	require.Equal(t, 5, queries)
}
