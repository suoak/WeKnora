package repository

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestEnterpriseWikiPolicyAffinityExactRootWithoutSQL(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	store := NewEnterpriseAccessRepository(db)
	var queries atomic.Int32
	failure := errors.New("affinity must never execute SQL")
	block := func(tx *gorm.DB) { queries.Add(1); _ = tx.AddError(failure) }
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:affinity_no_query", block))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:affinity_no_row", block))
	require.NoError(t, store.VerifyWikiPolicyStoreDB(db))
	require.NoError(t, store.VerifyWikiPolicyStoreDB(db.Session(&gorm.Session{NewDB: true})))
	driver, ok := db.Dialector.(*sqlite.Dialector)
	require.True(t, ok)
	other, err := gorm.Open(sqlite.Open(driver.DSN), &gorm.Config{})
	require.NoError(t, err)
	pool, err := other.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(other), access.ErrForbidden, "same DSN has a different actual root pool")
	store.db = other // negative internal mutation: receiver pointer did not change
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(db), access.ErrForbidden)
	store.db = db
	parent := db.Begin()
	require.NoError(t, parent.Error)
	defer parent.Rollback()
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(parent), access.ErrForbidden)
	require.ErrorIs(t, NewEnterpriseAccessRepository(parent).VerifyWikiPolicyStoreDB(db), access.ErrForbidden)
	require.NoError(t, parent.Rollback().Error, "pure check neither commits nor rolls back the parent")
	require.Zero(t, queries.Load())
}

func TestEnterpriseWikiPolicyAffinityNilErrorAndCancellation(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	store := NewEnterpriseAccessRepository(db)
	var absent *EnterpriseAccessRepository
	require.ErrorIs(t, absent.VerifyWikiPolicyStoreDB(db), access.ErrForbidden)
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(nil), access.ErrForbidden)
	require.ErrorIs(t, NewEnterpriseAccessRepository(nil).VerifyWikiPolicyStoreDB(db), access.ErrForbidden)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(db.WithContext(ctx)), context.Canceled)
	require.ErrorIs(t, NewEnterpriseAccessRepository(db.WithContext(ctx)).VerifyWikiPolicyStoreDB(db), context.Canceled)
	failure := errors.New("synthetic existing DB dependency error")
	failed := db.Session(&gorm.Session{})
	_ = failed.AddError(failure)
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(failed), failure)
	require.ErrorIs(t, NewEnterpriseAccessRepository(failed).VerifyWikiPolicyStoreDB(db), failure)
	malformed := &gorm.DB{Statement: &gorm.Statement{Context: nil}}
	require.ErrorIs(t, store.VerifyWikiPolicyStoreDB(malformed), access.ErrForbidden)
}
