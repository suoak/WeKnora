//go:build portal_tx_final_probe

package service

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	fileadapter "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestPortalTxFinalProbeUnsupportedCannotBecomeAllow(t *testing.T) {
	probe, err := NewPortalTxFinalProbe(nil, nil)
	require.ErrorIs(t, err, access.ErrTxFinalUnsupported)
	require.Nil(t, probe)
	probe, err = NewPortalTxFinalProbe(&gorm.DB{}, nil)
	require.ErrorIs(t, err, access.ErrTxFinalUnsupported)
	require.Nil(t, probe)
	require.ErrorIs(t, probe.Verify(context.Background(), nil), access.ErrTxFinalUnsupported)
	probe = &PortalTxFinalProbe{}
	require.ErrorIs(t, probe.Verify(context.Background(), nil), access.ErrTxFinalUnsupported)
}

func TestPortalTxFinalProbeRejectsInheritedExactCallbackBeforeDB(t *testing.T) {
	for _, kind := range []string{"exact_document", "source_read_guard"} {
		t.Run(kind, func(t *testing.T) {
			pool, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() {
				mock.ExpectClose()
				require.NoError(t, pool.Close())
			})
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
				DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
			})
			require.NoError(t, err)
			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			source := &PortalMCPKnowledge{personalRecovery: &PersonalRecovery{
				service: &FeishuPersonalService{knowledge: &knowledgeService{
					fileSvc: fileadapter.NewLocalFileService(t.TempDir(), ""),
				}}, store: &personalManifestStore{root: t.TempDir()},
			}}
			assembly := &PortalTxFinalProbe{db: db, source: source}
			original, err := assembly.composeAuthority(db)
			require.NoError(t, err)
			probe, err := NewPortalTxFinalProbe(db, original.portal)
			require.NoError(t, err, "valid factory shape; empty-probe rejection cannot satisfy this test")
			calls := 0
			callback := func(context.Context) error { calls++; return nil }
			ctx := context.Background()
			if kind == "exact_document" {
				ctx, err = types.WithExactDocumentScope(ctx, types.ExactDocumentScope{
					TenantID: 1, KnowledgeID: "synthetic", KBID: "synthetic", Read: callback,
					Commit: func(*gorm.DB) error { return nil },
				})
				require.NoError(t, err)
				calls = 0 // Construction checks once; Verify must not invoke it.
			} else {
				// Only the front context gate rejects this opaque source callback.
				// Removing it attempts an unexpected BEGIN: sqlmock rejects that
				// attempt, and ErrorIs(UNSUPPORTED) below must fail.
				ctx = types.WithFeishuSourceReadGuard(ctx, callback)
			}
			// No BEGIN/query/exec expectation: Verify must reject before any SQL.
			err = probe.Verify(ctx, []*access.PortalKBTarget{nil})
			require.ErrorIs(t, err, access.ErrTxFinalUnsupported)
			require.Zero(t, calls, "an old source owner closure must never be executed")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPortalTxFinalProbeRejectsInheritedOutputCollectorBeforeDB(t *testing.T) {
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "synthetic"})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "synthetic", Role: types.TenantRoleViewer})
	guarded, output, err := access.WithDocumentReadOutput(ctx)
	require.NoError(t, err)
	// An unusable DB makes any accidental transaction/query attempt fail.
	// The collector must be rejected before the adapter touches that DB.
	probe := &PortalTxFinalProbe{db: &gorm.DB{}, source: &PortalMCPKnowledge{Resolver: &access.PortalMCPResolver{}}}
	err = probe.Verify(guarded, []*access.PortalKBTarget{nil})
	require.ErrorIs(t, err, access.ErrTxFinalUnsupported)
	require.Error(t, output(), "the original empty output fence remains intact; no RR callback was appended")
}

func TestPortalTxFinalProbeAllActualRepositoryOwnersAreTransactionBound(t *testing.T) {
	pool, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		mock.ExpectClose()
		mock.ExpectClose() // The two simultaneous transactions own two pool connections.
		require.NoError(t, pool.Close())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	source := &PortalMCPKnowledge{
		personalRecovery: &PersonalRecovery{service: &FeishuPersonalService{knowledge: &knowledgeService{
			fileSvc: fileadapter.NewLocalFileService(t.TempDir(), ""),
		}}, store: &personalManifestStore{root: t.TempDir()}},
	}
	assembly := &PortalTxFinalProbe{db: db, source: source}
	original, err := assembly.composeAuthority(db)
	require.NoError(t, err)
	probe, err := NewPortalTxFinalProbe(db, original.portal)
	require.NoError(t, err, "factory must perform zero SQL")
	mock.ExpectBegin()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	owned, ok := tx.Statement.ConnPool.(*sql.Tx)
	require.True(t, ok)
	require.NotNil(t, owned)
	graph, err := probe.bind(tx)
	require.NoError(t, err)
	// Inspect actual concrete repository/service owners without unsafe or
	// substitute collaborators. Every reachable active connection must be this
	// exact sql.Tx. NewAuthTokenRepository intentionally creates a distinct GORM
	// session to discard credential logging; its wrapper identity is not a new
	// transaction. Keep that privacy behavior and inspect Statement.ConnPool.
	dbType := reflect.TypeOf((*gorm.DB)(nil))
	seen := map[uintptr]bool{}
	owners := 0
	sessions := 0
	var walk func(reflect.Value, string)
	walk = func(value reflect.Value, path string) {
		if !value.IsValid() {
			return
		}
		if value.Type() == dbType {
			require.False(t, value.IsNil())
			require.True(t, txFinalDBValueHasOwnedTransaction(value, owned),
				"owner %s must use the exact current sql.Tx, never a root pool or another transaction", path)
			if value.Pointer() != reflect.ValueOf(tx).Pointer() {
				sessions++
			}
			owners++
			return
		}
		switch value.Kind() {
		case reflect.Interface:
			if !value.IsNil() {
				walk(value.Elem(), path)
			}
		case reflect.Pointer:
			if value.IsNil() || seen[value.Pointer()] {
				return
			}
			seen[value.Pointer()] = true
			walk(value.Elem(), path)
		case reflect.Struct:
			for i := 0; i < value.NumField(); i++ {
				walk(value.Field(i), path+"."+value.Type().Field(i).Name)
			}
		}
	}
	walk(reflect.ValueOf(graph), "graph")
	require.GreaterOrEqual(t, owners, 20, "cover the real authority graph, not one snapshot repository")
	require.Positive(t, sessions, "inspect the actual privacy-preserving repository session too")
	require.NoError(t, mock.ExpectationsWereMet(), "graph binding must perform zero SQL")
	t.Run("root_pool_rejected", func(t *testing.T) {
		require.False(t, txFinalDBValueHasOwnedTransaction(reflect.ValueOf(db), owned))
	})
	t.Run("same_transaction_session_allowed", func(t *testing.T) {
		clone := tx.Session(&gorm.Session{Logger: logger.Discard}).WithContext(context.Background())
		require.NotSame(t, tx, clone)
		require.Same(t, owned, clone.Statement.ConnPool)
		require.True(t, txFinalDBValueHasOwnedTransaction(reflect.ValueOf(clone), owned))
	})
	mock.ExpectBegin()
	other := db.Begin()
	require.NoError(t, other.Error)
	t.Run("different_transaction_rejected", func(t *testing.T) {
		require.NotSame(t, owned, other.Statement.ConnPool)
		require.False(t, txFinalDBValueHasOwnedTransaction(reflect.ValueOf(other), owned))
	})
	mock.ExpectRollback()
	require.NoError(t, other.Rollback().Error)
	mock.ExpectRollback()
	require.NoError(t, tx.Rollback().Error)
	require.NoError(t, mock.ExpectationsWereMet(), "graph binding must perform zero SQL")
}

// Reflection reads only exported GORM connection fields even when their owner
// is an unexported repository field. No unsafe, Interface(), wrapper-name
// allowlist or pointer exception is needed. Unknown/hidden pools fail closed.
func txFinalDBValueHasOwnedTransaction(value reflect.Value, owned *sql.Tx) bool {
	if owned == nil || !value.IsValid() || value.Type() != reflect.TypeOf((*gorm.DB)(nil)) || value.IsNil() {
		return false
	}
	statement := value.Elem().FieldByName("Statement")
	if statement.IsNil() {
		return false
	}
	pool := statement.Elem().FieldByName("ConnPool")
	if pool.IsNil() {
		return false
	}
	active := pool.Elem()
	return active.Type() == reflect.TypeOf((*sql.Tx)(nil)) && !active.IsNil() &&
		active.Pointer() == reflect.ValueOf(owned).Pointer()
}
