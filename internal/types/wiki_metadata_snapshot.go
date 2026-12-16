package types

import (
	"context"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

type wikiMetadataSnapshotKey struct{}

type wikiMetadataSnapshot struct {
	pool   gorm.ConnPool
	active atomic.Bool
	budget wikiMetadataProofBudget
}

func (s *wikiMetadataSnapshot) owns(db *gorm.DB) bool {
	if s == nil || !s.active.Load() || db.Name() != "sqlite" || s.pool == nil || db.Statement.ConnPool == nil {
		return false
	}
	t := reflect.TypeOf(s.pool)
	return t == reflect.TypeOf(db.Statement.ConnPool) && t.Comparable() && s.pool == db.Statement.ConnPool
}

// WithWikiAssetMetadataSnapshot binds private proof accounting to an EXISTING
// server-owned SQLite operation transaction. It neither starts/completes that
// transaction nor selects any approved row. All caller/source/private guards
// remain independently necessary. No header, request field or mutable global
// creates this state; the public operation adapter is its sole production caller.
func WithWikiAssetMetadataSnapshot(ctx context.Context, tx *gorm.DB, read func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tx.Name() != "sqlite" || !AssetLifecycleGuardsEnabled(tx) {
		return read(ctx)
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrAssetNotVisible
	}
	if previous, ok := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot); ok {
		if !previous.owns(tx) {
			return ErrAssetNotVisible
		}
		return read(ctx)
	}
	owner := &wikiMetadataSnapshot{pool: tx.Statement.ConnPool}
	owner.active.Store(true)
	defer owner.active.Store(false)
	scoped := context.WithValue(ctx, wikiMetadataSnapshotKey{}, owner)
	if err := read(scoped); err != nil {
		return err
	}
	return scoped.Err()
}
