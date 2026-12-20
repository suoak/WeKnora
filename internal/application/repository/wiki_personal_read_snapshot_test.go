package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiPersonalSnapshotExplicitStoreUsesSameOwnerAndRefusesOtherDB(t *testing.T) {
	ctx, db, _ := wikiSnapshotFixture(t)
	_, otherDB, _ := wikiSnapshotFixture(t)
	store, other := &PersonalWikiStore{DB: db}, &PersonalWikiStore{DB: otherDB}
	var retained context.Context
	err := store.WithWikiInteractiveSnapshot(ctx, func(scoped context.Context, current *PersonalWikiStore) error {
		retained = scoped
		owner := scoped.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot)
		require.True(t, wikiSamePool(owner.tx.Statement.ConnPool, current.DB.Statement.ConnPool))
		require.True(t, current.DB.Statement.Context == scoped)
		require.NotSame(t, store, current, "construct an explicit scoped store, never copy a policy mutex/cache")
		require.NoError(t, current.WithWikiInteractiveSnapshot(scoped, func(nested context.Context, next *PersonalWikiStore) error {
			require.True(t, wikiSamePool(current.DB.Statement.ConnPool, next.DB.Statement.ConnPool))
			require.True(t, nested == scoped)
			var n int
			if err := next.DB.Raw("SELECT 1").Scan(&n).Error; err != nil {
				return err
			}
			require.Equal(t, 1, n)
			return nil
		}))
		require.ErrorIs(t, other.WithWikiInteractiveSnapshot(scoped, func(context.Context, *PersonalWikiStore) error {
			t.Fatal("wrong store must never reach callback")
			return nil
		}), ErrWikiMCPInputsChanged)
		for _, changed := range []context.Context{
			types.WithCaller(scoped, types.Caller{TenantID: 1, UserID: "different-caller", Role: types.TenantRoleViewer}),
			context.WithValue(scoped, types.TenantRoleContextKey, types.TenantRoleAdmin),
		} {
			require.ErrorIs(t, current.WithWikiInteractiveSnapshot(changed, func(context.Context, *PersonalWikiStore) error {
				t.Fatal("changed policy must not enter a nested personal operation")
				return nil
			}), ErrWikiMCPInputsChanged)
		}
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, store.WithWikiInteractiveSnapshot(retained, func(context.Context, *PersonalWikiStore) error {
		t.Fatal("expired owner callback")
		return nil
	}), ErrWikiMCPInputsChanged)
}

func TestWikiPersonalSnapshotPreservesCallerOwnedTransaction(t *testing.T) {
	ctx, db, _ := wikiSnapshotFixture(t)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("CREATE TABLE personal_parent_marker(value INTEGER)").Error)
	store := &PersonalWikiStore{DB: tx}
	require.NoError(t, store.WithWikiInteractiveSnapshot(ctx, func(_ context.Context, current *PersonalWikiStore) error {
		return current.DB.Exec("INSERT INTO personal_parent_marker VALUES(1)").Error
	}))
	require.NoError(t, tx.Exec("INSERT INTO personal_parent_marker VALUES(2)").Error, "parent remains active")
	var count int64
	require.NoError(t, tx.Raw("SELECT COUNT(*) FROM personal_parent_marker").Scan(&count).Error)
	require.EqualValues(t, 2, count)
	require.NoError(t, tx.Rollback().Error)
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE name='personal_parent_marker'").Scan(&count).Error)
	require.Zero(t, count, "operation never commits a caller-owned transaction")
}

func TestWikiPersonalSnapshotNonInteractiveDoesNotStartOwner(t *testing.T) {
	_, db, _ := wikiSnapshotFixture(t)
	ctx := context.Background()
	require.NoError(t, (&PersonalWikiStore{DB: db}).WithWikiInteractiveSnapshot(ctx, func(current context.Context, store *PersonalWikiStore) error {
		require.True(t, current == ctx)
		require.Nil(t, current.Value(wikiSQLiteSnapshotKey{}))
		require.True(t, wikiSamePool(db.Statement.ConnPool, store.DB.Statement.ConnPool))
		return nil
	}))
}

func TestWikiPersonalSnapshotDiscardsFailureAndPreservesCancellation(t *testing.T) {
	ctx, db, _ := wikiSnapshotFixture(t)
	store := &PersonalWikiStore{DB: db}
	failure := errors.New("synthetic complete personal read failure")
	require.ErrorIs(t, store.WithWikiInteractiveSnapshot(ctx, func(context.Context, *PersonalWikiStore) error { return failure }), failure)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.WithWikiInteractiveSnapshot(ctx, func(context.Context, *PersonalWikiStore) error {
		t.Fatal("cancelled operation callback")
		return nil
	}), context.Canceled)
	require.Error(t, (*PersonalWikiStore)(nil).WithWikiInteractiveSnapshot(ctx, nil))
}
