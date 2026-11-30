//go:build portal_tx_final_probe

package service

import (
	"context"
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
		require.NoError(t, pool.Close())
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
	mock.ExpectRollback()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	graph, err := probe.bind(tx)
	require.NoError(t, err)
	// Inspect actual concrete repository/service owners without unsafe or
	// substitute collaborators. Every reachable DB pointer must be this tx.
	dbType := reflect.TypeOf((*gorm.DB)(nil))
	seen := map[uintptr]bool{}
	owners := 0
	var walk func(reflect.Value)
	walk = func(value reflect.Value) {
		if !value.IsValid() {
			return
		}
		if value.Type() == dbType {
			require.False(t, value.IsNil())
			require.Equal(t, reflect.ValueOf(tx).Pointer(), value.Pointer())
			owners++
			return
		}
		switch value.Kind() {
		case reflect.Interface:
			if !value.IsNil() {
				walk(value.Elem())
			}
		case reflect.Pointer:
			if value.IsNil() || seen[value.Pointer()] {
				return
			}
			seen[value.Pointer()] = true
			walk(value.Elem())
		case reflect.Struct:
			for i := 0; i < value.NumField(); i++ {
				walk(value.Field(i))
			}
		}
	}
	walk(reflect.ValueOf(graph))
	require.GreaterOrEqual(t, owners, 20, "cover the real authority graph, not one snapshot repository")
	require.NoError(t, tx.Rollback().Error)
	require.NoError(t, mock.ExpectationsWereMet(), "graph binding must perform zero SQL")
}
