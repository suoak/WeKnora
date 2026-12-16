package repository

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiSnapshotFixture(t *testing.T) (context.Context, *gorm.DB, interfaces.WikiPageRepository) {
	t.Helper()
	db, err := types.EnableAssetLifecycleGuards(setupTaskQueueTestDB(t))
	require.NoError(t, err)
	ctx := WithWikiInteractiveRead(types.WithCaller(context.Background(), types.Caller{
		TenantID: 1, UserID: "fixture-caller", Role: types.TenantRoleViewer,
	}))
	return ctx, db, NewWikiPageRepository(db)
}

func TestWikiSQLiteOperationOwnerNestedWrongDBAndStale(t *testing.T) {
	ctx, _, repo := wikiSnapshotFixture(t)
	_, otherDB, otherRepo := wikiSnapshotFixture(t)
	var retained context.Context
	var used *gorm.DB
	err := WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, scopedRepo interfaces.WikiPageRepository, tx *gorm.DB) error {
		retained, used = scoped, tx
		require.NoError(t, WithWikiInteractiveSnapshot(scoped, scopedRepo,
			func(nested context.Context, _ interfaces.WikiPageRepository, db *gorm.DB) error {
				require.True(t, wikiSamePool(tx.Statement.ConnPool, db.Statement.ConnPool))
				require.Equal(t, scoped, nested)
				return nil
			}))
		require.ErrorIs(t, WithWikiInteractiveSnapshot(scoped, otherRepo,
			func(context.Context, interfaces.WikiPageRepository, *gorm.DB) error {
				t.Fatal("wrong DB callback")
				return nil
			}),
			ErrWikiMCPInputsChanged)
		_, err := wikiSQLiteSnapshotDB(scoped, otherDB)
		require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
		wrong := types.WithCaller(scoped, types.Caller{TenantID: 2, UserID: "other", Role: types.TenantRoleViewer})
		require.ErrorIs(t, WithWikiInteractiveSnapshot(wrong, scopedRepo,
			func(context.Context, interfaces.WikiPageRepository, *gorm.DB) error {
				t.Fatal("wrong caller callback")
				return nil
			}),
			ErrWikiMCPInputsChanged)
		wrongScope := context.WithValue(scoped, types.WebKnowledgeAccessContextKey, new(int))
		require.ErrorIs(t, WithWikiInteractiveSnapshot(wrongScope, scopedRepo,
			func(context.Context, interfaces.WikiPageRepository, *gorm.DB) error {
				t.Fatal("changed policy scope callback")
				return nil
			}), ErrWikiMCPInputsChanged)
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, WithWikiInteractiveSnapshot(retained, repo,
		func(context.Context, interfaces.WikiPageRepository, *gorm.DB) error {
			t.Fatal("inactive callback")
			return nil
		}),
		ErrWikiMCPInputsChanged)
	var n int
	require.ErrorIs(t, used.Raw("SELECT 1").Row().Scan(&n), sql.ErrTxDone)
}

func TestWikiSQLiteOperationErrorCancelPanicAndParentOwnership(t *testing.T) {
	for _, mode := range []string{"error", "cancel", "panic", "parent"} {
		t.Run(mode, func(t *testing.T) {
			ctx, db, repo := wikiSnapshotFixture(t)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var used *gorm.DB
			failure := errors.New("synthetic read failure")
			if mode == "parent" {
				parent := db.Begin()
				require.NoError(t, parent.Error)
				repo = NewWikiPageRepository(parent)
				t.Cleanup(func() { _ = parent.Rollback().Error })
			}
			invoke := func() error {
				return WithWikiInteractiveSnapshot(ctx, repo,
					func(_ context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
						used = tx
						switch mode {
						case "error":
							return failure
						case "cancel":
							cancel()
						case "panic":
							panic(failure)
						}
						return nil
					})
			}
			if mode == "panic" {
				require.PanicsWithValue(t, failure, func() { _ = invoke() })
			} else {
				err := invoke()
				switch mode {
				case "error":
					require.ErrorIs(t, err, failure)
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
				case "parent":
					require.NoError(t, err)
				}
			}
			var n int
			err := used.Raw("SELECT 1").Row().Scan(&n)
			if mode == "parent" {
				require.NoError(t, err)
				require.Equal(t, 1, n)
			} else {
				require.Error(t, err)
			}
		})
	}
}
