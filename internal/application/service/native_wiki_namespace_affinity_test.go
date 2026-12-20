package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func nativeNamespaceServiceRoots(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "namespace-affinity.db")
	open := func() *gorm.DB {
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		return db
	}
	// Same actual database path, different original *sql.DB pools.
	return open(), open()
}

func nativeNamespaceServiceCases(root, foreign *gorm.DB) []struct {
	name    string
	service any
	replace func()
} {
	user := &userService{userRepo: repository.NewUserRepository(root)}
	member := &tenantMemberService{repo: repository.NewTenantMemberRepository(root)}
	tenant := &tenantService{repo: repository.NewTenantRepository(root)}
	kb := &knowledgeBaseService{repo: repository.NewKnowledgeBaseRepository(root)}
	// KB constructors perform existing capability probes during fixture setup,
	// BEFORE the no-I/O measurement. Affinity itself performs no such probes.
	foreignKB := repository.NewKnowledgeBaseRepository(foreign)
	return []struct {
		name    string
		service any
		replace func()
	}{
		{"user", user, func() { user.userRepo = repository.NewUserRepository(foreign) }},
		{"member", member, func() { member.repo = repository.NewTenantMemberRepository(foreign) }},
		{"tenant", tenant, func() { tenant.repo = repository.NewTenantRepository(foreign) }},
		{"kb", kb, func() { kb.repo = foreignKB }},
	}
}

func nativeNamespaceBlockIO(t *testing.T, db *gorm.DB, calls *atomic.Int32) {
	t.Helper()
	block := func(work *gorm.DB) {
		calls.Add(1)
		_ = work.AddError(errors.New("pure native namespace affinity attempted SQL"))
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:native_namespace_affinity", block))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:native_namespace_affinity", block))
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:native_namespace_affinity", block))
}

type (
	nativeNamespacePromotedUserService   struct{ *userService }
	nativeNamespacePromotedMemberService struct{ *tenantMemberService }
	nativeNamespacePromotedTenantService struct{ *tenantService }
	nativeNamespacePromotedKBService     struct{ *knowledgeBaseService }
	nativeNamespaceWrappedUserRepo       struct{ interfaces.UserRepository }
)

// If dispatched by optional-method presence instead of exact repository type,
// this fake check could claim that a foreign root is acceptable.
func (nativeNamespaceWrappedUserRepo) VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error {
	panic("unsupported repository affinity method must never be invoked")
}

func TestNativeWikiNamespaceServiceAffinityCurrentActualReadDependencies(t *testing.T) {
	root, foreign := nativeNamespaceServiceRoots(t)
	cases := nativeNamespaceServiceCases(root, foreign)
	var calls atomic.Int32
	nativeNamespaceBlockIO(t, root, &calls)
	nativeNamespaceBlockIO(t, foreign, &calls)
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(test.service, root))
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(test.service, root.Session(&gorm.Session{NewDB: true})))
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, foreign), access.ErrForbidden,
				"same file/IDs are not an actual shared root pool")
			test.replace()
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, root), access.ErrForbidden,
				"current underlying native repository must be checked, not cached service-pointer identity")
		})
	}
	require.Zero(t, calls.Load())
}

func TestNativeWikiNamespaceServiceAffinityRejectsPromotedAndWrappedDependencies(t *testing.T) {
	root, foreign := nativeNamespaceServiceRoots(t)
	cases := nativeNamespaceServiceCases(root, foreign)
	var calls atomic.Int32
	nativeNamespaceBlockIO(t, root, &calls)
	nativeNamespaceBlockIO(t, foreign, &calls)
	wrappers := []any{
		&nativeNamespacePromotedUserService{cases[0].service.(*userService)},
		&nativeNamespacePromotedMemberService{cases[1].service.(*tenantMemberService)},
		&nativeNamespacePromotedTenantService{cases[2].service.(*tenantService)},
		&nativeNamespacePromotedKBService{cases[3].service.(*knowledgeBaseService)},
	}
	for _, wrapper := range wrappers {
		require.NoError(t, wrapper.(interface{ VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error }).VerifyNativeWikiNamespaceStoreDB(root),
			"Go promotion cannot authenticate outer identity; this is why the closed dispatcher is mandatory")
		require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(wrapper, root), access.ErrForbidden)
	}
	unsupported := &userService{userRepo: nativeNamespaceWrappedUserRepo{repository.NewUserRepository(foreign)}}
	require.NotPanics(t, func() { require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(unsupported, root), access.ErrForbidden) })
	for _, absent := range []any{nil, (*userService)(nil), (*tenantMemberService)(nil), (*tenantService)(nil), (*knowledgeBaseService)(nil), &userService{}, &tenantMemberService{}, &tenantService{}, &knowledgeBaseService{}} {
		require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(absent, root), access.ErrForbidden)
	}
	require.Zero(t, calls.Load())
}

func TestNativeWikiNamespaceServiceAffinityPreservesOperationalErrorsAndParent(t *testing.T) {
	root, foreign := nativeNamespaceServiceRoots(t)
	cases := nativeNamespaceServiceCases(root, foreign)
	parent := root.Begin()
	require.NoError(t, parent.Error)
	defer parent.Rollback()
	var calls atomic.Int32
	nativeNamespaceBlockIO(t, root, &calls)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failure := errors.New("actual existing namespace DB error identity")
	failed := root.Session(&gorm.Session{})
	_ = failed.AddError(failure)
	grafted := root.Session(&gorm.Session{Context: context.Background(), Initialized: true})
	grafted.Statement.ConnPool = foreign.Statement.ConnPool
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, root.WithContext(ctx)), context.Canceled)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, failed), failure)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, parent), access.ErrForbidden)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, grafted), access.ErrForbidden)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(test.service, nil), access.ErrForbidden)
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(test.service, root))
		})
	}
	require.NoError(t, parent.Rollback().Error, "pure affinity never commits or rolls back a held caller transaction")
	require.Zero(t, calls.Load())
}
