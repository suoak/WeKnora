package repository

import (
	"context"
	"database/sql"
	"reflect"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

type wikiSQLiteSnapshotKey struct{}

type wikiSQLiteSnapshot struct {
	original gorm.ConnPool
	tx       *gorm.DB
	caller   types.Caller
	tenant   uint64
	scopes   [5]any
	active   atomic.Bool
}

func wikiSQLiteScopeValues(ctx context.Context) [5]any {
	return [5]any{
		ctx.Value(types.WebKnowledgeAccessContextKey), ctx.Value(types.WebWorkspaceAccessContextKey),
		ctx.Value(types.PrincipalContextKey), ctx.Value(types.TenantIDContextKey), ctx.Value(types.UserIDContextKey),
	}
}

func wikiSQLiteSameScopes(a, b [5]any) bool {
	for i, value := range a {
		if value == nil || b[i] == nil {
			if value != nil || b[i] != nil {
				return false
			}
			continue
		}
		t := reflect.TypeOf(value)
		// Compare opaque policy objects by exact pointer identity. Never copy
		// their mutexes or compare mutable observation caches with DeepEqual.
		if t != reflect.TypeOf(b[i]) || !t.Comparable() || value != b[i] {
			return false
		}
	}
	return true
}

func wikiSamePool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() && a == b
}

func (s *wikiSQLiteSnapshot) accepts(ctx context.Context, db *gorm.DB) bool {
	return s != nil && s.active.Load() && db.Name() == "sqlite" &&
		(wikiSamePool(db.Statement.ConnPool, s.original) || wikiSamePool(db.Statement.ConnPool, s.tx.Statement.ConnPool)) &&
		types.WorkspaceWebReadTenant(ctx) == s.tenant && types.CallerFromContext(ctx) == s.caller &&
		wikiSQLiteSameScopes(s.scopes, wikiSQLiteScopeValues(ctx))
}

// WithWikiInteractiveSnapshot is an INTERNAL server callback boundary, never
// request/model input. The callback must buffer all values: it may not emit an
// HTTP/MCP body. Only the outer operation owns transaction completion. Native
// scoped repositories, shared/personal adapters and final snapshot proofs must
// receive the supplied exact handle; inherited context alone does not bind DBs.
// PostgreSQL and non-interactive/generation paths retain existing semantics.
func WithWikiInteractiveSnapshot(ctx context.Context, repo interfaces.WikiPageRepository,
	read func(context.Context, interfaces.WikiPageRepository, *gorm.DB) error,
) error {
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return ErrWikiMCPUnverified
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if existing, ok := ctx.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot); ok {
		if !WikiInteractiveReadActive(ctx) || !existing.accepts(ctx, r.db) {
			return ErrWikiMCPInputsChanged
		}
		tx := existing.tx.WithContext(ctx)
		return read(ctx, NewWikiPageRepository(tx), tx)
	}
	if !WikiInteractiveReadActive(ctx) || r.db.Name() != "sqlite" || !types.AssetLifecycleGuardsEnabled(r.db) {
		return read(ctx, repo, r.db.WithContext(ctx))
	}
	ctx = types.WithAssetReadScope(ctx)
	owner := &wikiSQLiteSnapshot{
		original: r.db.Statement.ConnPool, caller: types.CallerFromContext(ctx),
		tenant: types.WorkspaceWebReadTenant(ctx), scopes: wikiSQLiteScopeValues(ctx),
	}
	execute := func(tx *gorm.DB) error {
		owner.tx = tx
		owner.active.Store(true)
		defer owner.active.Store(false)
		scoped := context.WithValue(ctx, wikiSQLiteSnapshotKey{}, owner)
		return types.WithWikiAssetMetadataSnapshot(scoped, tx, func(scoped context.Context) error {
			tx := tx.WithContext(scoped)
			if err := read(scoped, NewWikiPageRepository(tx), tx); err != nil {
				return err
			}
			if err := scoped.Err(); err != nil {
				return err
			}
			return types.CheckLegacyReadScope(tx)
		})
	}
	if _, parent := r.db.Statement.ConnPool.(gorm.TxCommitter); parent {
		// Never commit/rollback a caller-owned transaction. Failure propagates
		// to its existing owner, which must discard its entire buffered result.
		return execute(r.db.WithContext(ctx))
	}
	return r.db.WithContext(ctx).Transaction(execute, &sql.TxOptions{ReadOnly: true})
}

// wikiSQLiteSnapshotDB is restrictive routing, not an authority grant. It is
// used only by explicitly audited read adapters, never general ORM callbacks.
func wikiSQLiteSnapshotDB(ctx context.Context, db *gorm.DB) (*gorm.DB, error) {
	owner, ok := ctx.Value(wikiSQLiteSnapshotKey{}).(*wikiSQLiteSnapshot)
	if !ok {
		return db.WithContext(ctx), nil
	}
	if !owner.accepts(ctx, db) {
		return nil, ErrWikiMCPInputsChanged
	}
	return owner.tx.WithContext(ctx), nil
}
