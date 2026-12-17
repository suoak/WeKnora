package types

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func k1PlainContext() context.Context {
	ctx := WithCaller(context.Background(), Caller{UserID: "K1-human", TenantID: 1, Role: TenantRoleViewer})
	ctx = WithPrincipal(ctx, Principal{Type: PrincipalWebUser, ID: "K1-human"})
	ctx = context.WithValue(ctx, UserIDContextKey, "K1-human")
	return WithExecutionTenant(ctx, 1)
}

func TestNativeWikiK1ContextProfileRejectsObservableBypasses(t *testing.T) {
	keys := []any{ordinaryTaskReadKey{}, kbDeletionMetadataKey{}, evaluationCorpusScopeKey{}, legacyWikiCleanupKey{}, legacyKBAdminMetadataKey{}, localSourceContentReadContextKey, exactDocumentScopeKey{}, wikiVerifiedReadKey{}, privateKBOwnerFactKey{}, syncExecutionContextKey{}, knowledgeBaseCatalogKey{}, wikiNativeOperationKey{}, wikiNativeExecutionKey{}, wikiMetadataSnapshotKey{}, wikiMetadataStagingKey{}, legacyReadScopeContextKey, TenantAPIKeyScopeContextKey, SystemAdminContextKey}
	for n, key := range keys {
		t.Run([]string{"task", "deletion", "evaluation", "cleanup", "admin", "local", "exact", "wiki", "owner_fact", "sync", "catalog", "native_operation", "execution", "snapshot", "staging", "legacy_scope", "api_key", "system_admin"}[n], func(t *testing.T) {
			for _, value := range []any{false, 0, (*int)(nil)} {
				require.Error(t, CheckNativeWikiKBPlainContext(context.WithValue(k1PlainContext(), key, value)))
			}
		})
	}
	require.NoError(t, CheckNativeWikiKBPlainContext(k1PlainContext()))
	require.Error(t, CheckNativeWikiKBPlainContext(nil))
}

func TestNativeWikiK1ContextRequiresActualConsistentHumanKeys(t *testing.T) {
	for _, mode := range []string{"missing_user", "missing_principal", "missing_caller", "wrong_user", "synthetic", "api", "wrong_tenant", "wrong_role"} {
		t.Run(mode, func(t *testing.T) {
			ctx := k1PlainContext()
			switch mode {
			case "missing_user":
				ctx = context.WithValue(ctx, UserIDContextKey, nil)
			case "missing_principal":
				ctx = context.WithValue(ctx, PrincipalContextKey, nil)
			case "missing_caller":
				ctx = context.WithValue(ctx, CallerContextKey, nil)
			case "wrong_user":
				ctx = context.WithValue(ctx, UserIDContextKey, "foreign")
			case "synthetic":
				ctx = context.WithValue(ctx, UserIDContextKey, "system-1")
			case "api":
				ctx = context.WithValue(ctx, PrincipalContextKey, Principal{Type: PrincipalAPITenant, ID: "K1-human"})
			case "wrong_tenant":
				ctx = context.WithValue(ctx, TenantIDContextKey, uint64(2))
			case "wrong_role":
				ctx = context.WithValue(ctx, TenantRoleContextKey, TenantRoleAdmin)
			}
			require.Error(t, CheckNativeWikiKBPlainContext(ctx))
		})
	}
	ctx, cancel := context.WithCancel(k1PlainContext())
	cancel()
	require.ErrorIs(t, CheckNativeWikiKBPlainContext(ctx), context.Canceled)
}

func TestNativeWikiK1ForeignIssuedContextRefusesAtCheckedSeams(t *testing.T) {
	sqlDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(false))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	mock.ExpectQuery("select sqlite_version\\(\\)").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("3.45.1"))
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true})
	require.NoError(t, err)
	// Data-only enrollment deliberately lacks a live access owner. It must
	// NEVER authorize this ordinary pool or make an SQL call at checked seams.
	ctx, err := EnrollNativeWikiKBContext(k1PlainContext(), &NativeWikiKBGuardInventory{})
	require.NoError(t, err)
	foreign := db.WithContext(ctx)
	_, err = PrivateKBOwner(foreign, "kb")
	require.ErrorIs(t, err, ErrNativeWikiKBLifecycle)
	require.ErrorIs(t, CheckEvaluationCorpusRead(foreign, ""), ErrNativeWikiKBLifecycle)
	require.ErrorIs(t, CheckKnowledgeSourceAuthority(foreign, "", ""), ErrNativeWikiKBLifecycle)
	require.ErrorIs(t, (&KnowledgeBase{ID: "kb"}).AfterFind(foreign), ErrNativeWikiKBLifecycle)
	require.NoError(t, mock.ExpectationsWereMet())
	// Entirely ordinary unissued roots keep exact existing errors/no-op.
	cause := errors.New("native original sentinel")
	require.Same(t, cause, endNativeWikiKBStep(db, "kb", NativeWikiKBPrivateOwner, cause))
	require.NoError(t, checkNativeWikiKBPresence(db))
}

func TestNativeWikiK1DirectPolicyHeadersRefuseIssuedForeignRoots(t *testing.T) {
	for _, name := range []string{"private_absent", "private_present", "asset_absent", "asset_present", "legacy_absent", "legacy_present"} {
		t.Run(name, func(t *testing.T) {
			sqlDB, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(false))
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			mock.ExpectQuery("select sqlite_version\\(\\)").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("3.45.1"))
			db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true})
			require.NoError(t, err)
			// Presence-only variants, not fabricated guard/source authorization:
			// these ordinary pools can never execute an issued K1 call.
			if name == "private_present" || name == "asset_present" || name == "legacy_present" {
				db.Plugins[privateKBGuard] = privateKBPlugin{private: true}
				db.Plugins[assetLifecyclePluginName] = assetLifecyclePlugin{}
			}
			ctx, err := EnrollNativeWikiKBContext(k1PlainContext(), &NativeWikiKBGuardInventory{})
			require.NoError(t, err)
			foreign := db.WithContext(ctx)
			for _, wrapped := range []bool{false, true} {
				current := foreign
				if wrapped {
					current = foreign.Session(&gorm.Session{Initialized: true})
					pool := &k1ForeignWrappedPool{sqlDB}
					current.Config.ConnPool = pool
					current.Statement.ConnPool = pool
				}
				switch name {
				case "private_absent", "private_present":
					err = CheckPrivateKBRead(current, "doc", "")
				case "asset_absent", "asset_present":
					err = CheckAssetDocumentRead(current, "doc", "")
				default:
					err = CheckLegacySourceRead(current, "doc", "")
				}
				require.ErrorIs(t, err, ErrNativeWikiKBLifecycle)
			}
			// No enrollment retains the exact no-KB/no-document ordinary returns.
			ordinary := db.WithContext(k1PlainContext())
			require.NoError(t, CheckPrivateKBRead(ordinary, "", ""))
			require.NoError(t, CheckAssetDocumentRead(ordinary, "", ""))
			require.NoError(t, CheckLegacySourceRead(ordinary, "", ""))
			require.NoError(t, mock.ExpectationsWereMet(), "every issued refusal precedes policy SQL and guard early returns")
		})
	}
}

type k1ForeignWrappedPool struct{ gorm.ConnPool }

type k1HideMarker struct{ context.Context }

func (c k1HideMarker) Value(key any) any {
	if _, ok := key.(nativeKBContextKey); ok {
		return nil
	}
	return c.Context.Value(key)
}

func TestNativeWikiK1RetainedEnrollmentRejectsNilAndForeignPartners(t *testing.T) {
	i := &NativeWikiKBGuardInventory{}
	ctx, err := EnrollNativeWikiKBContext(k1PlainContext(), i)
	require.NoError(t, err)
	marker := ctx.Value(nativeKBContextKey{}).(*nativeKBMarker)
	require.NoError(t, i.CheckContext(ctx)) // identity data only, never a live pool
	config := &gorm.Config{Plugins: map[string]gorm.Plugin{nativeKBEnrollmentKey: &nativeKBCarrier{marker}}}
	require.NoError(t, i.CheckEnrollment(config, ctx))
	for _, mode := range []string{"nil", "typed_nil", "wrong", "foreign", "wrapper"} {
		t.Run(mode, func(t *testing.T) {
			changed := ctx
			switch mode {
			case "nil":
				changed = context.WithValue(ctx, nativeKBContextKey{}, nil)
			case "typed_nil":
				changed = context.WithValue(ctx, nativeKBContextKey{}, (*nativeKBMarker)(nil))
			case "wrong":
				changed = context.WithValue(ctx, nativeKBContextKey{}, false)
			case "foreign":
				copy := *marker
				copy.inventory = &NativeWikiKBGuardInventory{}
				changed = context.WithValue(ctx, nativeKBContextKey{}, &copy)
			case "wrapper":
				changed = k1HideMarker{ctx}
			}
			db := &gorm.DB{Config: &gorm.Config{Plugins: map[string]gorm.Plugin{nativeKBEnrollmentKey: &nativeKBCarrier{marker}}}}
			db.Statement = &gorm.Statement{DB: db, Context: changed}
			_, issued, err := nativeKBPool(db)
			require.True(t, issued)
			require.Error(t, err)
			require.Error(t, i.CheckContext(changed))
			require.Error(t, i.CheckEnrollment(config, changed))
		})
	}
	// Both independent evidence and marker deliberately removed on an ordinary
	// DB are indistinguishable from ordinary absence; no universal key claim.
	ordinary := &gorm.DB{Config: &gorm.Config{Plugins: map[string]gorm.Plugin{}}}
	ordinary.Statement = &gorm.Statement{DB: ordinary, Context: context.Background()}
	_, issued, err := nativeKBPool(ordinary)
	require.False(t, issued)
	require.NoError(t, err)
}
