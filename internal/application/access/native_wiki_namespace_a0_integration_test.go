package access_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func nativeA0Actual(t *testing.T) (*gorm.DB, interfaces.UserService, interfaces.TenantMemberService, interfaces.TenantService) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "actual-a0.db")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.User{}, &types.TenantMember{}))
	require.NoError(t, db.Create(&types.Tenant{ID: 1, Name: "A0 synthetic tenant", Status: "active"}).Error)
	require.NoError(t, db.Create(&types.User{ID: "a0-user", Username: "a0-reader", Email: "a0@example.invalid", PasswordHash: "SYNTHETIC", TenantID: 1, IsActive: true}).Error)
	require.NoError(t, db.Create(&types.TenantMember{UserID: "a0-user", TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive}).Error)
	users := service.NewUserService(nil, repository.NewUserRepository(db), nil, nil, nil, nil)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(db), nil, nil, nil)
	tenants := service.NewTenantService(repository.NewTenantRepository(db), nil)
	return db, users, members, tenants
}

func TestNativeWikiA0ActualSQLiteFourPathsAndRelease(t *testing.T) {
	for _, mode := range []string{"user", "member", "members", "tenants", "empty_tenants", "missing_member", "missing_user"} {
		t.Run(mode, func(t *testing.T) {
			db, users, members, tenants := nativeA0Actual(t)
			var queries atomic.Int32
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:a0_query_count", func(*gorm.DB) { queries.Add(1) }))
			h, err := access.NewNativeWikiA0ForTest(db, users, members, tenants)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close(false, nil) })
			require.Zero(t, queries.Load(), "construction/factory allocation must not query")
			_, err = h.Users().GetUserByID(h.Context(), "a0-user")
			require.ErrorIs(t, err, access.ErrNativeWikiNamespaceExpired)
			require.NoError(t, h.Activate())
			require.Error(t, h.Activate())
			var readErr error
			switch mode {
			case "user":
				row, err := h.Users().GetUserByID(h.Context(), "a0-user")
				readErr = err
				require.NoError(t, err)
				require.Equal(t, "a0-user", row.ID)
			case "member":
				row, err := h.Members().GetMembership(h.Context(), "a0-user", 1)
				readErr = err
				require.NoError(t, err)
				require.Equal(t, "a0-user", row.UserID)
			case "members":
				rows, err := h.Members().ListByUser(h.Context(), "a0-user")
				readErr = err
				require.NoError(t, err)
				require.Len(t, rows, 1)
			case "tenants":
				rows, err := h.Tenants().GetTenantsByIDs(h.Context(), []uint64{1})
				readErr = err
				require.NoError(t, err)
				require.Len(t, rows, 1)
			case "empty_tenants":
				rows, err := h.Tenants().GetTenantsByIDs(h.Context(), nil)
				readErr = err
				require.NoError(t, err)
				require.NotNil(t, rows)
				require.Empty(t, rows)
			case "missing_member":
				row, err := h.Members().GetMembership(h.Context(), "absent", 1)
				readErr = err
				require.NoError(t, err)
				require.Nil(t, row)
			case "missing_user":
				row, err := h.Users().GetUserByID(h.Context(), "absent")
				readErr = err
				require.ErrorIs(t, err, repository.ErrUserNotFound)
				require.Nil(t, row)
			}
			want := int32(1)
			if mode == "empty_tenants" {
				want = 0
			}
			require.Equal(t, want, queries.Load())
			closeErr := h.Close(readErr == nil, readErr)
			if readErr == nil {
				require.NoError(t, closeErr)
			} else {
				require.ErrorIs(t, closeErr, repository.ErrUserNotFound)
			}
			_, err = users.GetUserByID(context.Background(), "a0-user")
			require.NoError(t, err, "original maxopen1 root is usable only after confirmed release")
			row, err := h.Users().GetUserByID(h.Context(), "a0-user")
			require.Error(t, err)
			require.Nil(t, row)
		})
	}
}

type nativeA0WrappedService struct {
	interfaces.UserService
	calls *atomic.Int32
}

func (s nativeA0WrappedService) VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error {
	s.calls.Add(1)
	return nil
}

func (s nativeA0WrappedService) NativeWikiNamespaceA0Users(*gorm.DB) (access.WebUserLookup, error) {
	panic("wrapped factory executed")
}

func TestNativeWikiA0ActualFactoriesRefuseBeforeDriver(t *testing.T) {
	for _, mode := range []string{"wrapped", "foreign_root", "parent", "prepared", "nil_context", "changed_context", "active_factory", "wrong_role"} {
		t.Run(mode, func(t *testing.T) {
			db, users, members, tenants := nativeA0Actual(t)
			var queries, calls atomic.Int32
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:a0_no_query", func(*gorm.DB) { queries.Add(1) }))
			switch mode {
			case "wrapped":
				h, err := access.NewNativeWikiA0ForTest(db, nativeA0WrappedService{users, &calls}, members, tenants)
				require.Error(t, err)
				require.Nil(t, h)
				require.Zero(t, calls.Load())
			case "foreign_root":
				other, _, _, _ := nativeA0Actual(t)
				h, err := access.NewNativeWikiA0ForTest(other, users, members, tenants)
				require.Error(t, err)
				require.Nil(t, h)
			case "parent":
				parent := db.Begin()
				require.NoError(t, parent.Error)
				h, err := access.NewNativeWikiA0ForTest(parent, users, members, tenants)
				require.Error(t, err)
				require.Nil(t, h)
				require.NoError(t, parent.Rollback().Error)
			case "prepared":
				prepared := db.Session(&gorm.Session{PrepareStmt: true})
				h, err := access.NewNativeWikiA0ForTest(prepared, users, members, tenants)
				require.Error(t, err)
				require.Nil(t, h)
			default:
				h, err := access.NewNativeWikiA0ForTest(db, users, members, tenants)
				require.NoError(t, err)
				t.Cleanup(func() { _ = h.Close(false, nil) })
				require.NoError(t, h.Activate())
				switch mode {
				case "nil_context":
					row, err := h.Users().GetUserByID(nil, "a0-user")
					require.ErrorIs(t, err, access.ErrNativeWikiNamespaceNilContext)
					require.Nil(t, row)
				case "changed_context":
					row, err := h.Users().GetUserByID(context.WithValue(h.Context(), types.CallerContextKey, types.Caller{TenantID: 99}), "a0-user")
					require.Error(t, err)
					require.Nil(t, row)
				case "active_factory":
					factory := users.(interface {
						NativeWikiNamespaceA0Users(*gorm.DB) (access.WebUserLookup, error)
					})
					_, err := factory.NativeWikiNamespaceA0Users(h.Frame())
					require.Error(t, err)
				case "wrong_role":
					call, err := access.BeginNativeWikiNamespaceA0FacadeRead(h.Frame(), h.Context(), access.NativeWikiNamespaceA0Users)
					require.NoError(t, err)
					require.Error(t, access.CheckNativeWikiNamespaceA0RepositoryRead(h.Frame(), call.ReadContext(), access.NativeWikiNamespaceA0Members, db))
					require.NoError(t, call.Finish(nil))
				}
			}
			require.Zero(t, queries.Load())
		})
	}
}

func TestNativeWikiA0NativeCompletionPanicAndNestedQuery(t *testing.T) {
	for _, mode := range []string{"panic", "nested", "paused_completion"} {
		t.Run(mode, func(t *testing.T) {
			db, users, members, tenants := nativeA0Actual(t)
			entered, release := make(chan struct{}), make(chan struct{})
			panicValue := &struct{ value string }{"unchanged panic identity"}
			var queries atomic.Int32
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:a0_driver_count", func(*gorm.DB) { queries.Add(1) }))
			require.NoError(t, db.Callback().Query().After("gorm:query").Before("gorm:after_query").Register("test:a0_native_completion", func(work *gorm.DB) {
				if work.Statement.Table != "users" {
					return
				}
				switch mode {
				case "panic":
					panic(panicValue)
				case "nested":
					var n int64
					_ = work.AddError(work.Session(&gorm.Session{NewDB: true}).Raw("SELECT 1").Scan(&n).Error)
				case "paused_completion":
					close(entered)
					<-release
				}
			}))
			h, err := access.NewNativeWikiA0ForTest(db, users, members, tenants)
			require.NoError(t, err)
			h.ShortCleanup()
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				_ = h.Close(false, nil)
			})
			require.NoError(t, h.Activate())
			switch mode {
			case "panic":
				func() {
					defer func() { require.Same(t, panicValue, recover()) }()
					_, _ = h.Users().GetUserByID(h.Context(), "a0-user")
					t.Fatal("panic lost")
				}()
				require.Error(t, h.Close(false, nil))
			case "nested":
				row, err := h.Users().GetUserByID(h.Context(), "a0-user")
				require.ErrorIs(t, err, access.ErrNativeWikiNamespaceUnsupportedTerminal)
				require.Nil(t, row)
			case "paused_completion":
				done := make(chan error, 1)
				go func() {
					row, err := h.Users().GetUserByID(h.Context(), "a0-user")
					if row != nil {
						done <- errors.New("late data escaped")
						return
					}
					done <- err
				}()
				<-entered
				require.ErrorIs(t, h.Close(false, nil), access.ErrNativeWikiNamespaceReleaseUnconfirmed)
				close(release)
				require.Error(t, <-done)
			}
			require.EqualValues(t, 1, queries.Load())
		})
	}
}

func TestNativeWikiA0ResultSchemaContainsNoExecutableHandles(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var visit func(reflect.Type)
	visit = func(typ reflect.Type) {
		if seen[typ] {
			return
		}
		seen[typ] = true
		if typ == reflect.TypeOf(time.Time{}) || typ == reflect.TypeOf(gorm.DeletedAt{}) {
			return
		}
		require.False(t, typ.Kind() == reflect.Func || typ.Kind() == reflect.Chan || typ.Kind() == reflect.UnsafePointer, "executable field type %v", typ)
		require.False(t, typ.PkgPath() == "database/sql" || typ.PkgPath() == "gorm.io/gorm", "database handle field %v", typ)
		switch typ.Kind() {
		case reflect.Pointer, reflect.Array, reflect.Slice:
			visit(typ.Elem())
		case reflect.Map:
			visit(typ.Key())
			visit(typ.Elem())
		case reflect.Interface:
			require.Zero(t, typ.NumMethod(), "executable interface field %v", typ)
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				visit(typ.Field(i).Type)
			}
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(types.User{}), reflect.TypeOf(types.TenantMember{}), reflect.TypeOf(types.Tenant{})} {
		visit(typ)
	}
}
