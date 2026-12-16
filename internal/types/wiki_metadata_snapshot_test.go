package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiMetadataProofOwnerRequiresActiveExactTransaction(t *testing.T) {
	db := assetReadFixture(t)
	other := assetReadFixture(t)
	ctx := context.Background()
	require.ErrorIs(t, WithWikiAssetMetadataSnapshot(ctx, db, func(context.Context) error {
		t.Fatal("nontransaction must not create proof owner")
		return nil
	}), ErrAssetNotVisible)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	var retained context.Context
	err := WithWikiAssetMetadataSnapshot(ctx, tx, func(scoped context.Context) error {
		retained = scoped
		owner := scoped.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
		require.True(t, owner.owns(tx))
		require.False(t, owner.owns(other))
		require.NoError(t, owner.budget.consume(scoped, 64, 1024, 2048, 0))
		require.NoError(t, WithWikiAssetMetadataSnapshot(scoped, tx, func(nested context.Context) error {
			require.Same(t, owner, nested.Value(wikiMetadataSnapshotKey{}))
			require.Equal(t, 64, owner.budget.candidates, "nested read must not reset aggregate proof limits")
			return nil
		}))
		otherTx := other.Begin()
		require.NoError(t, otherTx.Error)
		defer otherTx.Rollback()
		require.ErrorIs(t, WithWikiAssetMetadataSnapshot(scoped, otherTx, func(context.Context) error {
			t.Fatal("wrong transaction must not inherit proof state")
			return nil
		}), ErrAssetNotVisible)
		return nil
	})
	require.NoError(t, err)
	owner := retained.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
	require.False(t, owner.owns(tx))
	require.ErrorIs(t, WithWikiAssetMetadataSnapshot(retained, tx, func(context.Context) error {
		t.Fatal("expired callback state must not be reusable")
		return nil
	}), ErrAssetNotVisible)
	var value int
	require.NoError(t, tx.Raw("SELECT 1").Row().Scan(&value), "proof accounting must not commit its parent")
	require.Equal(t, 1, value)
}
