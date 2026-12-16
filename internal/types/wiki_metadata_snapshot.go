package types

import (
	"context"
	"reflect"
	"sync/atomic"

	"gorm.io/gorm"
)

type wikiMetadataSnapshotKey struct{}

type wikiMetadataSnapshot struct {
	pool      gorm.ConnPool
	active    atomic.Bool
	budget    wikiMetadataProofBudget
	authority WikiReadAuthoritySnapshot
}

func (s *wikiMetadataSnapshot) owns(db *gorm.DB) bool {
	if s == nil || !s.active.Load() || db == nil || db.Config == nil || db.Dialector == nil || db.Statement == nil || db.Statement.Context == nil ||
		db.Name() != "sqlite" || s.pool == nil || db.Statement.ConnPool == nil || !s.authority.Matches(db.Statement.Context) {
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
func WithWikiAssetMetadataSnapshot(ctx context.Context, tx *gorm.DB, read func(context.Context) error, readers ...WikiReadGrantIdentityReader) error {
	if ctx == nil || tx == nil || tx.Config == nil || tx.Dialector == nil || tx.Statement == nil || read == nil {
		return ErrAssetNotVisible
	}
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
		if len(readers) != 0 || !previous.owns(tx.WithContext(ctx)) {
			return ErrAssetNotVisible
		}
		return read(ctx)
	}
	if len(readers) > 1 {
		return ErrAssetNotVisible
	}
	var reader WikiReadGrantIdentityReader
	if len(readers) == 1 {
		reader = readers[0]
	}
	authority, err := CaptureWikiReadAuthority(ctx, reader)
	if err != nil {
		return err
	}
	owner := &wikiMetadataSnapshot{pool: tx.Statement.ConnPool, authority: authority}
	owner.active.Store(true)
	defer owner.active.Store(false)
	scoped := context.WithValue(ctx, wikiMetadataSnapshotKey{}, owner)
	if err := read(scoped); err != nil {
		return err
	}
	return scoped.Err()
}
