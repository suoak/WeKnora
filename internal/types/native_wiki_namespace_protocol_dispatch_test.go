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

// Header refusal units only. Synthetic marker/flags never stand in for valid N
// authority: the actual valid-native path lives in migrated access tests.
func n1ForeignHeaderDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	pool, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(false))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	mock.ExpectQuery("select sqlite_version\\(\\)").WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow("3.45.1"))
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: pool}), &gorm.Config{DisableAutomaticPing: true})
	require.NoError(t, err)
	return db, mock
}

func TestNativeWikiN1ForeignIssuedHeadersBeforeEarlyReturns(t *testing.T) {
	for _, guards := range []bool{false, true} {
		name := "absent_guards"
		if guards {
			name = "present_guards"
		}
		t.Run(name, func(t *testing.T) {
			db, mock := n1ForeignHeaderDB(t)
			ctx := WithLegacyReadScope(k1PlainContext())
			marker := &nativeNMarker{inventory: &NativeWikiKBGuardInventory{}}
			ctx = context.WithValue(ctx, nativeNContextKey{}, marker)
			db = db.WithContext(ctx)
			db.Config.Plugins[nativeNEnrollmentKey] = &nativeNCarrier{marker}
			if guards {
				db.Config.Plugins[privateKBGuard] = privateKBPlugin{private: true}
				db.Config.Plugins[assetLifecyclePluginName] = assetLifecyclePlugin{}
			}
			for _, entry := range []func(*gorm.DB) error{func(q *gorm.DB) error { return CheckPrivateKBRead(q, "doc", "") }, func(q *gorm.DB) error { return CheckAssetDocumentRead(q, "doc", "kb") }, func(q *gorm.DB) error { return CheckLegacySourceRead(q, "doc", "kb") }, func(q *gorm.DB) error { return CheckEvaluationCorpusRead(q, "") }} {
				require.Error(t, entry(db))
				require.NoError(t, mock.ExpectationsWereMet())
			}
			for _, bad := range []any{nil, (*nativeNMarker)(nil), false} {
				badDB := db.WithContext(context.WithValue(ctx, nativeNContextKey{}, bad))
				require.Error(t, CheckPrivateKBRead(badDB, "doc", ""))
				require.Error(t, CheckAssetDocumentRead(badDB, "doc", "kb"))
				require.NoError(t, mock.ExpectationsWereMet())
			}
		})
	}
}

func TestNativeWikiN1OrdinaryHookErrorsAreNotWrapped(t *testing.T) {
	db, mock := n1ForeignHeaderDB(t)
	cause := errors.New("original ordinary error identity")
	knowledge := func() (err error) {
		err = cause
		defer finishNativeNamespaceKnowledgeHook(db, &Knowledge{}, &err)
		return
	}
	require.Same(t, cause, knowledge())
	kb := func() (err error) { err = cause; defer finishNativeWikiKBHook(db, &KnowledgeBase{}, &err); return }
	require.Same(t, cause, kb())
	require.Same(t, cause, endNativeWikiKBStep(db, "kb", NativeWikiKBManaged, cause))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNativeWikiN1UnissuedOrdinaryAndNilOverlayAreNotGrants(t *testing.T) {
	db, mock := n1ForeignHeaderDB(t)
	db = db.WithContext(context.WithValue(context.Background(), nativeNContextKey{}, nil))
	selected, err := selectNativeNamespaceProtocol(db)
	require.NoError(t, err)
	require.Equal(t, NativeWikiNamespaceProtocolOrdinary, selected.protocol)
	require.Nil(t, selected.n)
	require.Nil(t, selected.k1)
	require.NoError(t, CheckPrivateKBRead(db, "doc", ""))
	require.NoError(t, CheckAssetDocumentRead(db, "doc", "kb"))
	require.NoError(t, mock.ExpectationsWereMet())
	// An unissued root with no guard and an untyped nil key value cannot reveal
	// universal key presence. Retained issued DB/pool evidence is tested above.
}
