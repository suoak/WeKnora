package repository

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func nativeNamespaceAffinityRoot(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	pool, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	// This pure check needs no dialect, migrated schema or open GORM driver.
	// sqlmock has NO query/exec/ping expectations: no I/O is authorized.
	db := &gorm.DB{Config: &gorm.Config{ConnPool: pool}, Statement: &gorm.Statement{Context: context.Background(), ConnPool: pool}}
	db.Statement.DB = db
	return db, mock
}

func nativeNamespaceRepositoryCases() []struct {
	name string
	make func(*gorm.DB) any
} {
	return []struct {
		name string
		make func(*gorm.DB) any
	}{
		{"user", func(db *gorm.DB) any { return &userRepository{db: db} }},
		{"member", func(db *gorm.DB) any { return &tenantMemberRepository{db: db} }},
		{"tenant", func(db *gorm.DB) any { return &tenantRepository{db: db} }},
		{"kb", func(db *gorm.DB) any {
			return &knowledgeBaseRepository{db: db, contentClocks: true, contentDocuments: true, contentEntries: true}
		}},
	}
}

type (
	nativeNamespacePromotedUser   struct{ *userRepository }
	nativeNamespacePromotedMember struct{ *tenantMemberRepository }
	nativeNamespacePromotedTenant struct{ *tenantRepository }
	nativeNamespacePromotedKB     struct{ *knowledgeBaseRepository }
	nativeNamespacePoolWrapper    struct{ gorm.ConnPool }
	nativeNamespaceImpostor       struct{ called *bool }
)

func (f nativeNamespaceImpostor) VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error {
	*f.called = true
	return nil
}

func TestNativeWikiNamespaceRepositoryAffinityExactIdentityWithoutIO(t *testing.T) {
	for _, family := range nativeNamespaceRepositoryCases() {
		t.Run(family.name, func(t *testing.T) {
			root, mock := nativeNamespaceAffinityRoot(t)
			foreign, otherMock := nativeNamespaceAffinityRoot(t)
			store := family.make(root)
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(store, root))
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(store, root.Session(&gorm.Session{NewDB: true})))
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, foreign), access.ErrForbidden)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(foreign), root), access.ErrForbidden)
			// Grafted Config/Statement identity is not proof of a common root.
			grafted := root.Session(&gorm.Session{Context: context.Background(), Initialized: true})
			grafted.Statement.ConnPool = foreign.Statement.ConnPool
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, grafted), access.ErrForbidden)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(grafted), root), access.ErrForbidden)
			wrapped := root.Session(&gorm.Session{Context: context.Background(), Initialized: true})
			wrapped.Statement.ConnPool = &nativeNamespacePoolWrapper{ConnPool: root.Statement.ConnPool}
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, wrapped), access.ErrForbidden)
			require.NoError(t, VerifyNativeWikiNamespaceStoreDB(store, root), "session checks must not mutate the original handles")
			require.NoError(t, mock.ExpectationsWereMet())
			require.NoError(t, otherMock.ExpectationsWereMet())
		})
	}
}

func TestNativeWikiNamespaceRepositoryAffinityRejectsPromotedAndFakeReceivers(t *testing.T) {
	root, mock := nativeNamespaceAffinityRoot(t)
	for _, wrapper := range []any{
		&nativeNamespacePromotedUser{&userRepository{db: root}},
		&nativeNamespacePromotedMember{&tenantMemberRepository{db: root}},
		&nativeNamespacePromotedTenant{&tenantRepository{db: root}},
		&nativeNamespacePromotedKB{&knowledgeBaseRepository{db: root}},
	} {
		// This intentionally demonstrates the Go promotion limit; a method
		// presence check alone would accept the wrapper. The dispatcher must not.
		require.NoError(t, wrapper.(interface{ VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error }).VerifyNativeWikiNamespaceStoreDB(root))
		require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(wrapper, root), access.ErrForbidden)
	}
	called := false
	require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(nativeNamespaceImpostor{&called}, root), access.ErrForbidden)
	require.False(t, called, "unknown receiver methods must not execute")
	for _, store := range []any{nil, (*userRepository)(nil), (*tenantMemberRepository)(nil), (*tenantRepository)(nil), (*knowledgeBaseRepository)(nil)} {
		require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, root), access.ErrForbidden)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNativeWikiNamespaceRepositoryAffinityPreservesErrorsAndParent(t *testing.T) {
	for _, family := range nativeNamespaceRepositoryCases() {
		t.Run(family.name, func(t *testing.T) {
			root, mock := nativeNamespaceAffinityRoot(t)
			store := family.make(root)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, root.WithContext(ctx)), context.Canceled)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(root.WithContext(ctx)), root), context.Canceled)
			failure := errors.New("native namespace existing dependency identity")
			failed := root.Session(&gorm.Session{})
			_ = failed.AddError(failure)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, failed), failure)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(failed), root), failure)
			for _, malformed := range []*gorm.DB{nil, {}, {Config: &gorm.Config{}}, {Config: &gorm.Config{}, Statement: &gorm.Statement{Context: context.Background()}}} {
				require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, malformed), access.ErrForbidden)
				require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(malformed), root), access.ErrForbidden)
			}
			var nilPool *sql.DB
			nilRoot := &gorm.DB{Config: &gorm.Config{ConnPool: nilPool}, Statement: &gorm.Statement{Context: context.Background(), ConnPool: nilPool}}
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, nilRoot), access.ErrForbidden)
			mock.ExpectBegin()
			parent, err := root.Statement.ConnPool.(*sql.DB).Begin()
			require.NoError(t, err)
			parentHandle := &gorm.DB{Config: &gorm.Config{ConnPool: root.Config.ConnPool}, Statement: &gorm.Statement{Context: context.Background(), ConnPool: parent}}
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(store, parentHandle), access.ErrForbidden)
			require.ErrorIs(t, VerifyNativeWikiNamespaceStoreDB(family.make(parentHandle), root), access.ErrForbidden)
			mock.ExpectRollback()
			require.NoError(t, parent.Rollback(), "pure checks must neither commit nor roll back a parent")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
