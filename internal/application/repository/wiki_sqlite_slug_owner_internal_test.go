package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiSQLiteSlugReadRejectsInvalidOwnersBeforeSQL(t *testing.T) {
	ctx, db, repo := wikiSnapshotFixture(t)
	_, _, other := wikiSnapshotFixture(t)
	queries := 0
	const callback = "test:slug_invalid_owner"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(*gorm.DB) { queries++ }))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(callback)) })
	var retained context.Context
	require.NoError(t, WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, enrolled interfaces.WikiPageRepository, _ *gorm.DB) error {
		retained = scoped
		native := enrolled.(*wikiPageRepository)
		page, err, handled := native.getBySlugOwnedRead(scoped, "kb", "slug")
		require.False(t, handled, "authentic constructor owner must reuse its existing route")
		require.NoError(t, err)
		require.Nil(t, page)
		owner := scoped.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot)
		// Copy all capability data except the atomic lock itself. A copied live
		// capability must not inherit the constructor's nominal identity.
		copied := &wikiSQLiteSnapshot{self: owner.self, original: owner.original, originalContext: owner.originalContext, tx: owner.tx, caller: owner.caller, tenant: owner.tenant, authority: owner.authority}
		copied.active.Store(true)
		for _, value := range []any{copied, (*wikiSQLiteSnapshot)(nil), &wikiSQLiteSnapshot{}, false} {
			page, err := enrolled.GetBySlug(context.WithValue(scoped, wikiSQLiteSnapshotKey{}, value), "kb", "slug")
			require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
			require.Nil(t, page)
		}
		page, err = other.GetBySlug(scoped, "kb", "slug")
		require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
		require.Nil(t, page)
		wrong := types.WithCaller(scoped, types.Caller{TenantID: 2, UserID: "foreign", Role: types.TenantRoleViewer})
		page, err = enrolled.GetBySlug(wrong, "kb", "slug")
		require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
		require.Nil(t, page)
		return nil
	}))
	page, err := repo.GetBySlug(retained, "kb", "slug")
	require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
	require.Nil(t, page)
	require.Zero(t, queries)
}

func TestWikiSQLiteSlugReadDoesNotEnrollUnownedParentTx(t *testing.T) {
	ctx, db, _ := wikiSnapshotFixture(t)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "fixture-caller"})
	parent := db.Begin()
	require.NoError(t, parent.Error)
	defer parent.Rollback()
	repo := &wikiPageRepository{db: parent}
	page, err, handled := repo.getBySlugOwnedRead(ctx, "kb", "slug")
	require.False(t, handled)
	require.NoError(t, err)
	require.Nil(t, page)
	var n int
	require.NoError(t, parent.Raw("SELECT 1").Scan(&n).Error)
	require.Equal(t, 1, n, "caller still owns its unchanged live transaction")
}
