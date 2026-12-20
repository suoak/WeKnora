package repository

import (
	"context"
	"database/sql"
	"reflect"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

type wikiSQLiteSnapshotKey struct{}

type wikiSQLiteSnapshot struct {
	self     *wikiSQLiteSnapshot
	original gorm.ConnPool
	// Exact original pre-browser context; never reconstructed by stripping a
	// caller's existing page/task policy. Used only by private selected proof.
	originalContext context.Context
	tx              *gorm.DB
	caller          types.Caller
	tenant          uint64
	authority       types.WikiReadAuthoritySnapshot
	active          atomic.Bool
}

func wikiSamePool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() && a == b
}

func (s *wikiSQLiteSnapshot) accepts(ctx context.Context, db *gorm.DB) bool {
	return s != nil && s.self == s && s.active.Load() && s.original != nil &&
		s.tx != nil && s.tx.Config != nil && s.tx.Dialector != nil && s.tx.Statement != nil && s.tx.Statement.ConnPool != nil &&
		db != nil && db.Config != nil && db.Dialector != nil && db.Statement != nil && db.Name() == "sqlite" &&
		(wikiSamePool(db.Statement.ConnPool, s.original) || wikiSamePool(db.Statement.ConnPool, s.tx.Statement.ConnPool)) &&
		types.WorkspaceWebReadTenant(ctx) == s.tenant && types.CallerFromContext(ctx) == s.caller &&
		s.authority.Matches(ctx)
}

// Routing may accept the original pool solely to forward a nested adapter to
// its owner tx. Executing a private phase is stricter: never run proof/output
// SQL on that original pool while the owned single connection is held.
func (s *wikiSQLiteSnapshot) executes(ctx context.Context, db *gorm.DB) bool {
	return s != nil && s.tx != nil && s.tx.Statement != nil && s.accepts(ctx, db) &&
		wikiSamePool(db.Statement.ConnPool, s.tx.Statement.ConnPool)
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
	if !ok || r == nil || r.db == nil || ctx == nil || read == nil {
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
		return types.WithWikiAssetMetadataSnapshot(ctx, tx, func(ctx context.Context) error {
			return read(ctx, NewWikiPageRepository(tx.WithContext(ctx)), tx.WithContext(ctx))
		})
	}
	if !WikiInteractiveReadActive(ctx) || r.db.Name() != "sqlite" || !types.AssetLifecycleGuardsEnabled(r.db) {
		return read(ctx, repo, r.db.WithContext(ctx))
	}
	ctx = types.WithAssetReadScope(ctx)
	authority, err := types.CaptureWikiReadAuthority(ctx, access.WikiReadIdentity)
	if err != nil {
		return err
	}
	owner := &wikiSQLiteSnapshot{
		original: r.db.Statement.ConnPool, caller: types.CallerFromContext(ctx),
		tenant: types.WorkspaceWebReadTenant(ctx), authority: authority, originalContext: ctx,
	}
	owner.self = owner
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
		}, access.WikiReadIdentity)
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
