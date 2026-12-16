package repository

import (
	"context"
	"errors"
	"testing"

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
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, store.WithWikiInteractiveSnapshot(retained, func(context.Context, *PersonalWikiStore) error {
		t.Fatal("expired owner callback")
		return nil
	}), ErrWikiMCPInputsChanged)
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
