package types_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetExactParentLeaseRejectsAbsentStatement(t *testing.T) {
	for _, tx := range []*gorm.DB{nil, {}} {
		require.ErrorIs(t, types.HoldExactDocumentAssetParents(tx, 1, "kb", "a"), types.ErrExactDocumentScope)
		require.False(t, types.AssetWriteParentsHeld(tx, 1, "kb", "a"))
	}
}

func TestAssetExactParentLeaseTracksSavepointRollback(t *testing.T) {
	db := assetGenerationDB(t, "postgres")
	ctx := exactAssetLeaseContext(t, "a")
	outer := db.WithContext(ctx).Begin()
	require.NoError(t, outer.Error)
	defer outer.Rollback()
	rolledBack := errors.New("rollback nested source write")
	err := outer.Transaction(func(inner *gorm.DB) error {
		_, err := types.CheckExactDocumentCommit(inner, 1, "a", "kb")
		require.NoError(t, err)
		require.True(t, types.AssetWriteParentsHeld(inner, 1, "kb", "a"))
		return rolledBack
	})
	require.ErrorIs(t, err, rolledBack)
	require.False(t, types.AssetWriteParentsHeld(outer, 1, "kb", "a"),
		"GORM settings surviving rollback cannot stand in for released SQL locks")
	require.NoError(t, db.Transaction(func(probe *gorm.DB) error {
		return probe.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE NOWAIT").Error
	}))
	// Re-proving the current source after rollback acquires a fresh marker.
	require.NoError(t, outer.Transaction(func(inner *gorm.DB) error {
		_, err := types.CheckExactDocumentCommit(inner, 1, "a", "kb")
		return err
	}))
	require.True(t, types.AssetWriteParentsHeld(outer, 1, "kb", "a"),
		"successful nested source proof retains the actual parent locks")
	require.NoError(t, outer.SavePoint("asset_lease_after_hold").Error)
	require.NoError(t, outer.RollbackTo("asset_lease_after_hold").Error)
	require.True(t, types.AssetWriteParentsHeld(outer, 1, "kb", "a"),
		"rollback cannot revoke locks acquired before its savepoint")
	require.NoError(t, outer.Rollback().Error)
	held, err := types.CheckAssetWriteParentsHeld(outer, 1, "kb", "a")
	require.Error(t, err, "a closed transaction error must reach the mutation caller")
	require.False(t, held)
}

func exactAssetLeaseContext(t *testing.T, id string) context.Context {
	t.Helper()
	ctx := types.WithAssetTaskFence(types.WithExecutionTenant(context.Background(), 1), id, 0)
	ctx, err := types.WithExactDocumentScope(ctx, types.ExactDocumentScope{
		TenantID: 1, KnowledgeID: id, KBID: "kb",
		Read: func(context.Context) error { return nil },
		Commit: func(tx *gorm.DB) error {
			return types.HoldExactDocumentAssetParents(tx, 1, "kb", id)
		},
	})
	require.NoError(t, err)
	return ctx
}

func TestAssetExactParentLeaseIsTransactionAndOwnerBound(t *testing.T) {
	db := assetGenerationDB(t, "postgres")
	ctx := exactAssetLeaseContext(t, "a")
	require.ErrorIs(t, types.HoldExactDocumentAssetParents(db.WithContext(ctx), 1, "kb", "a"),
		types.ErrExactDocumentScope, "autocommit cannot retain parent locks")
	tx := db.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	_, err := types.CheckExactDocumentCommit(tx, 1, "a", "kb")
	require.NoError(t, err)
	require.True(t, types.AssetWriteParentsHeld(tx, 1, "kb", "a"))
	require.True(t, types.AssetWriteParentsHeld(tx.WithContext(ctx), 1, "kb", "a"),
		"GORM context clones preserve only this transaction's lease")
	require.False(t, types.AssetWriteParentsHeld(tx, 2, "kb", "a"))
	require.False(t, types.AssetWriteParentsHeld(tx, 1, "foreign", "a"))
	require.False(t, types.AssetWriteParentsHeld(tx, 1, "kb", "b"))
	require.False(t, types.AssetWriteParentsHeld(db.WithContext(tx.Statement.Context), 1, "kb", "a"),
		"copying request context cannot transfer a SQL transaction lease")
	other := db.WithContext(ctx).Begin()
	require.NoError(t, other.Error)
	defer other.Rollback()
	require.False(t, types.AssetWriteParentsHeld(other, 1, "kb", "a"))
}

func TestAssetExactParentShareLeaseDoesNotUpgradeAgainstSiblingWriter(t *testing.T) {
	db := assetGenerationDB(t, "postgres")
	ctx, cancel := context.WithTimeout(exactAssetLeaseContext(t, "a"), 5*time.Second)
	defer cancel()
	tx := db.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	_, err := types.CheckExactDocumentCommit(tx, 1, "a", "kb")
	require.NoError(t, err)
	sibling := db.WithContext(exactAssetLeaseContext(t, "b")).Begin()
	require.NoError(t, sibling.Error)
	defer sibling.Rollback()
	_, err = types.CheckExactDocumentCommit(sibling, 1, "b", "kb")
	require.NoError(t, err)

	// Both source commits retain KB SHARE. Publishing one document must not
	// request KB UPDATE and wait forever for the other valid source commit.
	require.NoError(t, types.WithAssetTaskRows(ctx, tx, "chunks", "id", []string{"same"},
		func(write *gorm.DB, ids []string) error {
			require.Equal(t, []string{"same"}, ids)
			return write.Exec("UPDATE chunks SET content='published' WHERE id IN ?", ids).Error
		}))
	var content string
	require.NoError(t, tx.Raw("SELECT content FROM chunks WHERE id='same'").Scan(&content).Error)
	require.Equal(t, "published", content)
	// A lifecycle transaction remains excluded for the entire source write.
	trash := db.Begin()
	require.NoError(t, trash.Error)
	var busy interface{ SQLState() string }
	require.ErrorAs(t, trash.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE NOWAIT").Error, &busy)
	require.Equal(t, "55P03", busy.SQLState(), "source parent locks must exclude lifecycle mutation")
	require.NoError(t, trash.Rollback().Error)
	require.NoError(t, sibling.Commit().Error)
	require.NoError(t, tx.Commit().Error)
	require.NoError(t, db.Transaction(func(write *gorm.DB) error {
		return write.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE NOWAIT").Error
	}))
}
