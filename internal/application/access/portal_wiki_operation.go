package access

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type (
	portalWikiOperationKey     struct{}
	portalWikiOperationReadKey struct{}
	portalWikiOperationBindKey struct{}
)

type portalWikiOperationBind struct {
	op     *portalWikiOperation
	target *PortalKBTarget
	pool   gorm.ConnPool
	parent context.Context
	active atomic.Bool
}

type portalWikiOperationRead struct {
	op     *portalWikiOperation
	target *PortalKBTarget
	pool   gorm.ConnPool
	lease  *portalWikiOperationBind
	active atomic.Bool
}

type portalWikiOperation struct {
	original  context.Context
	rootPool  gorm.ConnPool
	root      *gorm.DB
	pool      gorm.ConnPool
	authority types.WikiReadAuthoritySnapshot
	targets   map[*PortalKBTarget]portalWikiTargetIdentity
	active    atomic.Bool
	busy      atomic.Bool
	bindBusy  atomic.Bool
}

func portalWikiSamePool(a, b gorm.ConnPool) bool {
	if a == nil || b == nil {
		return false
	}
	t := reflect.TypeOf(a)
	return t == reflect.TypeOf(b) && t.Comparable() && a == b
}

func (op *portalWikiOperation) accepts(ctx context.Context, db *gorm.DB) error {
	if ctx == nil {
		return ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if op == nil || !op.active.Load() || ctx == nil || db == nil || db.Statement == nil ||
		db.Config == nil || db.Dialector == nil || op.root == nil || op.root.Statement == nil ||
		db.Name() != "sqlite" || !portalWikiSamePool(op.pool, db.Statement.ConnPool) ||
		ctx.Value(portalWikiOperationKey{}) != op || !op.authority.Matches(ctx) ||
		!portalWikiSamePool(op.rootPool, op.root.Statement.ConnPool) {
		return ErrForbidden
	}
	if raw := ctx.Value(portalWikiOperationBindKey{}); raw != nil {
		lease, ok := raw.(*portalWikiOperationBind)
		if !ok || lease == nil || !lease.active.Load() || lease.op != op || !portalWikiSamePool(lease.pool, op.pool) {
			return ErrForbidden
		}
	}
	return nil
}

func (op *portalWikiOperation) matches(ctx context.Context, db *gorm.DB, target *PortalKBTarget) error {
	if err := op.accepts(ctx, db); err != nil {
		return err
	}
	bound, ok := ctx.Value(portalWikiAuthorityKey{}).(*PortalKBTarget)
	if !ok || bound != target {
		return ErrForbidden
	}
	identity, ok := op.targets[target]
	if !ok || !identity.matches(target) {
		return ErrForbidden
	}
	lease, ok := ctx.Value(portalWikiOperationBindKey{}).(*portalWikiOperationBind)
	if !ok || lease == nil || !lease.active.Load() || lease.op != op || lease.target != target ||
		!portalWikiSamePool(lease.pool, op.pool) || !op.authority.Matches(lease.parent) {
		return ErrForbidden
	}
	if err := verifyPortalWikiPolicyPools(target, op.root); err != nil {
		return err
	}
	return nil
}

// Pure final fences run after each live callback and once over ALL targets.
// A later target's callback may mutate an earlier one. No new original-DB
// Revalidate call or permission is introduced by these identity checks.
func (op *portalWikiOperation) finalIdentity(ctx context.Context, target *PortalKBTarget) error {
	if ctx == nil {
		return ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if op == nil || op.root == nil || op.root.Statement == nil ||
		!portalWikiSamePool(op.rootPool, op.root.Statement.ConnPool) || !op.authority.Matches(ctx) {
		return ErrForbidden
	}
	identity, found := op.targets[target]
	if !found || !identity.matches(target) {
		return ErrForbidden
	}
	return verifyPortalWikiPolicyPools(target, op.root)
}

// WithPortalWikiSnapshot is an optional INTERNAL composition, not public
// routing. Targets must be actual independently resolved objects. The callback
// must buffer its output and use the supplied transaction/target contexts only.
// This adapter owns transaction release so fresh original authority can run
// afterward even on a single-connection SQLite database. A caller-owned parent
// transaction is refused: this adapter cannot release or commit its connection.
// The SQLite driver does not enforce TxOptions.ReadOnly: this is a trusted
// read-only callback contract, NOT an engine write sandbox.
func WithPortalWikiSnapshot(ctx context.Context, db *gorm.DB, targets []*PortalKBTarget,
	read func(context.Context, *gorm.DB,
		func(context.Context, *gorm.DB, *PortalKBTarget, func(context.Context, *gorm.DB) error) error) error,
) error {
	if ctx == nil || db == nil || db.Statement == nil || db.Config == nil || db.Dialector == nil ||
		db.Name() != "sqlite" || read == nil || len(targets) == 0 || len(targets) > 128 ||
		ctx.Value(portalWikiOperationKey{}) != nil {
		return ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if db.Error != nil {
		return db.Error
	}
	if _, parent := db.Statement.ConnPool.(gorm.TxCommitter); parent {
		return ErrForbidden
	}
	// Retain the exact original context for live preissue/postrelease checks.
	// WithAssetReadScope preserves an existing ledger and grants no authority.
	work := types.WithAssetReadScope(ctx)
	authority, err := types.CaptureWikiReadAuthority(work, WikiReadIdentity)
	if err != nil {
		return err
	}
	op := &portalWikiOperation{
		original: ctx, rootPool: db.Statement.ConnPool, root: db, authority: authority,
		targets: map[*PortalKBTarget]portalWikiTargetIdentity{},
	}
	ordered := append([]*PortalKBTarget(nil), targets...)
	resources := map[struct {
		tenant uint64
		kb     string
	}]bool{}
	for _, target := range ordered {
		if target == nil || target.descriptor.TenantID == 0 || target.descriptor.ID == "" || op.targets[target].valid {
			return ErrForbidden
		}
		key := struct {
			tenant uint64
			kb     string
		}{target.descriptor.TenantID, target.descriptor.ID}
		if resources[key] {
			return ErrForbidden
		}
		resources[key] = true
		if err := verifyPortalWikiPolicyPools(target, db); err != nil {
			return err
		}
		before, err := capturePortalWikiTarget(target)
		if err != nil {
			return err
		}
		if err := target.Revalidate(WithoutPortalSnapshotReads(ctx)); err != nil {
			return err
		}
		identity, err := capturePortalWikiTarget(target)
		if err != nil {
			return err
		}
		if !before.matches(target) {
			return ErrForbidden
		}
		op.targets[target] = identity
	}
	err = db.WithContext(work).Transaction(func(tx *gorm.DB) error {
		op.pool = tx.Statement.ConnPool
		op.active.Store(true)
		defer op.active.Store(false) // before release/commit and every panic/error
		scoped := context.WithValue(work, portalWikiOperationKey{}, op)
		// The callback-local compositor preserves any repository owner keys
		// added downstream. A prebuilt context list would lose those keys.
		bind := func(parent context.Context, current *gorm.DB, target *PortalKBTarget, use func(context.Context, *gorm.DB) error) error {
			if err := op.accepts(parent, current); err != nil {
				return err
			}
			identity, found := op.targets[target]
			if !found || !identity.matches(target) || use == nil {
				return ErrForbidden
			}
			if err := verifyPortalWikiPolicyPools(target, op.root); err != nil {
				return err
			}
			if !op.bindBusy.CompareAndSwap(false, true) {
				return ErrForbidden
			}
			defer op.bindBusy.Store(false)
			lease := &portalWikiOperationBind{op: op, target: target, pool: op.pool, parent: parent}
			lease.active.Store(true)
			defer lease.active.Store(false)
			bound := context.WithValue(parent, portalWikiAuthorityKey{}, target)
			bound = context.WithValue(bound, portalWikiOperationBindKey{}, lease)
			bound = context.WithValue(bound, portalWikiBoundaryKey{}, portalWikiBoundary{
				target: target, tenant: target.descriptor.TenantID, kb: target.descriptor.ID,
			})
			if err := use(bound, current.WithContext(bound)); err != nil {
				return err
			}
			return op.matches(bound, current, target)
		}
		if err := read(scoped, tx.WithContext(scoped), bind); err != nil {
			return err
		}
		if err := scoped.Err(); err != nil {
			return err
		}
		if op.busy.Load() || op.bindBusy.Load() || !authority.Matches(scoped) {
			return ErrForbidden
		}
		return scoped.Err()
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err // no completion on failure and no partial buffered output
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !portalWikiSamePool(op.rootPool, db.Statement.ConnPool) || !authority.Matches(work) {
		return ErrForbidden
	}
	// Run every original check once, including an empty page result. No phase
	// or snapshot cache can suppress a check. Failures only discard the buffer.
	var failures []error
	for _, target := range ordered {
		if err := op.finalIdentity(work, target); err != nil {
			failures = append(failures, err)
			continue // never invoke a mutated/malformed opaque target
		}
		failures = append(failures, target.Revalidate(WithoutPortalSnapshotReads(op.original)))
		failures = append(failures, op.finalIdentity(work, target))
	}
	for _, target := range ordered {
		failures = append(failures, op.finalIdentity(work, target))
	}
	failures = append(failures, ctx.Err())
	return errors.Join(failures...)
}

// WithPortalWikiReadTransaction composes an existing personal/shared read.
// Outside the explicit owner its original Begin/read transaction/finish order
// is unchanged. Inside, only the exact active target+pool may reuse preissue;
// all fresh checks belong to the owning adapter after transaction release.
// No exported Boolean or caller-supplied IDs can issue an operation binding.
func WithPortalWikiReadTransaction(ctx context.Context, db *gorm.DB, tenant uint64, kb string,
	read func(context.Context, *gorm.DB) error, options ...*sql.TxOptions,
) error {
	if ctx == nil || db == nil || db.Statement == nil || read == nil {
		return ErrForbidden
	}
	if db.Error != nil {
		return db.Error
	}
	if raw := ctx.Value(portalWikiOperationKey{}); raw != nil {
		op, ok := raw.(*portalWikiOperation)
		target, present := ctx.Value(portalWikiAuthorityKey{}).(*PortalKBTarget)
		if !ok || !present || target == nil || target.descriptor.TenantID != tenant || target.descriptor.ID != kb {
			return ErrForbidden
		}
		if err := op.matches(ctx, db, target); err != nil {
			return err
		}
		boundary, ok := ctx.Value(portalWikiBoundaryKey{}).(portalWikiBoundary)
		if !ok || boundary.target != target || boundary.tenant != tenant || boundary.kb != kb {
			return ErrForbidden
		}
		// SQLite operation reads are sequential. Refuse interleaving or nested
		// SAVEPOINT work rather than sharing a connection concurrently.
		if !op.busy.CompareAndSwap(false, true) {
			return ErrForbidden
		}
		defer op.busy.Store(false)
		lease := ctx.Value(portalWikiOperationBindKey{}).(*portalWikiOperationBind) // matches checked exact live lease
		phase := &portalWikiOperationRead{op: op, target: target, pool: op.pool, lease: lease}
		phase.active.Store(true)
		defer phase.active.Store(false)
		phased := context.WithValue(ctx, portalWikiOperationReadKey{}, phase)
		if err := read(phased, db.WithContext(phased)); err != nil {
			return err
		}
		return op.matches(ctx, db, target)
	}
	bound, finish, err := BeginPortalWikiRead(ctx, tenant, kb)
	if err != nil {
		return err
	}
	if err := db.WithContext(bound).Transaction(func(tx *gorm.DB) error { return read(bound, tx) }, options...); err != nil {
		return err
	}
	return finish()
}
