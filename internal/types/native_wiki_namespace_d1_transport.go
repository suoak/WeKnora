package types

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

var ErrNativeWikiNamespaceD1 = errors.New("native wiki namespace D1 transport refused")

// Finite terminal kinds for the private D1 subprofile of protocol N. These
// values are data-only identifiers, never SQL, callbacks or grants.
type NativeWikiNamespaceD1Kind uint8

const (
	NativeWikiNamespaceD1User NativeWikiNamespaceD1Kind = iota + 1
	NativeWikiNamespaceD1MemberGet
	NativeWikiNamespaceD1MemberList
	NativeWikiNamespaceD1Tenants
	NativeWikiNamespaceD1KnowledgeBase
	NativeWikiNamespaceD1KnowledgeBaseClock
	NativeWikiNamespaceD1KnowledgeBaseAddition
	NativeWikiNamespaceD1Document
	NativeWikiNamespaceD1PrivateOwner
	NativeWikiNamespaceD1Evaluation
	NativeWikiNamespaceD1AssetVersion
	NativeWikiNamespaceD1ExplicitRevocation
	NativeWikiNamespaceD1SourceClass
	NativeWikiNamespaceD1LocalAlive
	NativeWikiNamespaceD1ManagedTenant
	NativeWikiNamespaceD1DocumentDenied
	NativeWikiNamespaceD1WholeKBDenied
	NativeWikiNamespaceD1SourceHandoff
	NativeWikiNamespaceD1ObservedAssetVersions
	NativeWikiNamespaceD1LegacyAlive
	NativeWikiNamespaceD1LegacyInvalidSourceUnion
	NativeWikiNamespaceD1LegacyDeniedBatch
	NativeWikiNamespaceD1ProfileEncoding
	NativeWikiNamespaceD1ProfileOctetLength
)

func (k NativeWikiNamespaceD1Kind) valid() bool {
	return k >= NativeWikiNamespaceD1User && k <= NativeWikiNamespaceD1ProfileOctetLength
}

type NativeWikiNamespaceD1Phase uint8

// Fixed entry points of the original released observation recheck. These name
// synchronous production functions, never caller supplied executable work.
type NativeWikiNamespaceD1Released uint8

const (
	NativeWikiNamespaceD1ReleasedOwner NativeWikiNamespaceD1Released = iota + 1
	NativeWikiNamespaceD1ReleasedAssets
	NativeWikiNamespaceD1ReleasedSource
	NativeWikiNamespaceD1ReleasedHandoff
	NativeWikiNamespaceD1ReleasedPrivate
	NativeWikiNamespaceD1ReleasedAlive
	NativeWikiNamespaceD1ReleasedInvalid
	NativeWikiNamespaceD1ReleasedDenied
)

func beginNativeD1Released(db *gorm.DB, kind NativeWikiNamespaceD1Released, id, kb string) (bool, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return false, nil
	}
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.d1Released == nil {
		return false, nil
	}
	if m.pool == nil || !nativeNamespaceExactPool(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool {
		return false, ErrNativeWikiNamespaceD1
	}
	// Enabled-only fixed guard issuance point: the guard body's derived view
	// must carry a private one-use witness issued at the fixed clone site and
	// pass the nominal pool admission before any call can be opened. An
	// arbitrary or copied view has no witness and is refused here.
	if NativeEnabledReleasedTokenOf(db.Statement.Context) != nil {
		if err := releasedGuardViewAdmitted(db, kind); err != nil {
			return false, err
		}
	}
	owned, err := m.pool.NativeWikiNamespaceD1ReleasedBegin(db, kind, id, kb)
	if owned && err == nil {
		// Fixed lifecycle transition: bind the issued guard view to the live
		// call context inside package types only, after the nominal pool
		// admission/creation succeeded. Access never needs a rebind mutator.
		if tok := NativeEnabledReleasedTokenOf(db.Statement.Context); tok != nil {
			if !tok.rebindIssuedView(db) {
				return false, ErrNativeWikiNamespaceD1
			}
		}
	}
	return owned, err
}

func finishNativeD1Released(db *gorm.DB, kind NativeWikiNamespaceD1Released, result *error) {
	value := recover()
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	cause := *result
	if value != nil {
		cause = errors.Join(cause, ErrNativeWikiNamespaceD1)
	}
	if m == nil || m.pool == nil {
		*result = errors.Join(cause, ErrNativeWikiNamespaceD1)
	} else {
		doneErr := m.pool.NativeWikiNamespaceD1ReleasedDone(db, kind, cause)
		// Fixed lifecycle transition: release the top-level call slot inside
		// package types only after the nominal pool completion settled.
		if tok := NativeEnabledReleasedTokenOf(db.Statement.Context); tok != nil {
			tok.finishTopCall(db)
		}
		*result = errors.Join(cause, doneErr)
	}
	if value != nil {
		panic(value)
	}
}

const (
	NativeWikiNamespaceD1PhasePrefix NativeWikiNamespaceD1Phase = iota + 1
	NativeWikiNamespaceD1PhaseFrame
	NativeWikiNamespaceD1PhaseFresh
)

func (p NativeWikiNamespaceD1Phase) valid() bool {
	return p >= NativeWikiNamespaceD1PhasePrefix && p <= NativeWikiNamespaceD1PhaseFresh
}

const (
	NativeWikiNamespaceD1VersionNull uint8 = iota + 1
	NativeWikiNamespaceD1VersionText
	NativeWikiNamespaceD1VersionBlob
	NativeWikiNamespaceD1VersionInteger
	NativeWikiNamespaceD1VersionReal
)

type NativeWikiNamespaceD1Header struct {
	Kind          NativeWikiNamespaceD1Kind
	Phase         NativeWikiNamespaceD1Phase
	Count         uint64
	MaxRowBytes   uint64
	TotalBytes    uint64
	BadTypes      uint64
	Ordinal       uint64
	Version       [128]byte
	VersionLength uint8
	VersionClass  uint8
}

type NativeWikiNamespaceD1Predicate struct {
	Kind          NativeWikiNamespaceD1Kind
	Phase         NativeWikiNamespaceD1Phase
	Ordinal       uint64
	Count         uint64
	ReservedBytes uint64
	RowLimit      uint64
}

// NativeWikiNamespaceD1Terminal is a fixed, non-capability handle bound to one
// already-enrolled repository read. It exposes no SQL, DB, callback, query
// factory or transaction; copying it does not authorize a read. The unexported
// marker method prevents caller-defined implementations. Each method
// revalidates the exact enrolled owner, active call, phase, kind and header
// state in the nominal pool.
type NativeWikiNamespaceD1Terminal interface {
	HeaderBegin() error
	HeaderDone(header NativeWikiNamespaceD1Header, cause error) (NativeWikiNamespaceD1Predicate, error)
	MaterialBegin(predicate NativeWikiNamespaceD1Predicate) error
	MaterialDone(cause error) error
	nativeD1Terminal()
}

type nativeD1Terminal struct {
	db              *gorm.DB
	ctx             context.Context
	kind            NativeWikiNamespaceD1Kind
	enabledOriginal *gorm.DB
	enabledPending  bool
	installation    *legacyReadGuardPlugin
	scanTenantSet   bool
	scanHasTenant   bool
	scanTenant      uint64
}

type nativeEnabledD1Owner interface {
	NativeEnabledD1Selected(*gorm.DB, context.Context) error
	NativeEnabledD1Issue(*gorm.DB, *gorm.DB, context.Context, NativeWikiNamespaceD1Kind, NativeWikiNamespaceD1Terminal) error
}

// Pure concrete dispatch, not a source grant. Promoted/custom implementations
// and copied equivalent terminal objects do not become owner-issued instances.
// Only the private constructor below can expose a pending concrete instance.
func CheckNativeEnabledD1ConcreteTerminal(terminal NativeWikiNamespaceD1Terminal, original, view *gorm.DB, ctx context.Context, kind NativeWikiNamespaceD1Kind, pending bool) bool {
	t, ok := terminal.(*nativeD1Terminal)
	return ok && t != nil && original != nil && view != nil && ctx != nil && kind.valid() && t.enabledOriginal == original && t.db == view && t.ctx == ctx && t.kind == kind && t.enabledPending == pending
}

func (*nativeD1Terminal) nativeD1Terminal() {}

// Enabled Document tenure binding must be fixed BEFORE MaterialBegin so the
// material scan cannot begin with an unbound or re-bound tenant predicate.
func (t *nativeD1Terminal) tenantBoundBeforeMaterial() bool {
	return t == nil || t.kind != NativeWikiNamespaceD1Document || t.enabledOriginal == nil || t.scanTenantSet
}

// NativeWikiNamespaceD1Selected reports whether db with ctx selects the exact
// enrolled N/D1 subprofile. Ordinary and non-D1 N/K1/A0 return false, nil.
func NativeWikiNamespaceD1Selected(db *gorm.DB, ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrNativeWikiKBNilContext
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if db == nil || db.Config == nil || db.Statement == nil {
		return false, ErrNativeWikiNamespaceD1
	}
	if m, _ := ctx.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.enabled != nil {
		owner, ok := db.Statement.ConnPool.(nativeEnabledD1Owner)
		if !ok || !nativeNamespaceExactPool(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool || any(m.pool) != any(owner) {
			return false, ErrNativeWikiNamespaceD1
		}
		if err := owner.NativeEnabledD1Selected(db, ctx); err != nil {
			return false, err
		}
		return true, nil
	}
	view := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	selected, err := selectNativeNamespaceProtocol(view)
	if err != nil {
		return false, err
	}
	if selected.protocol != NativeWikiNamespaceProtocolN {
		return false, nil
	}
	m, ok := ctx.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil {
		return false, ErrNativeWikiNamespaceD1
	}
	if m.d1 == 0 {
		return false, nil
	}
	if !m.d1.valid() || m.pool == nil || m.pool != selected.n {
		return false, ErrNativeWikiNamespaceD1
	}
	return true, nil
}

// A pure branch discriminator only. The D1 reader must still authenticate the
// exact nominal owner and enrollment before IO; a marker never grants a read.
func nativeD1ReadIssued(db *gorm.DB) bool {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return false
	}
	if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1 != 0 {
		return true
	}
	c, _ := db.Plugins[nativeNEnrollmentKey].(*nativeNCarrier)
	return c != nil && c.marker != nil && c.marker.d1 != 0
}

// CheckNativeWikiNamespaceD1RepositoryRead performs the exact pre-SQL
// owner/subprofile/kind check and returns the fixed terminal handle. It is only
// for the D1-selected repository branch; non-D1 profiles return an error.
func CheckNativeWikiNamespaceD1RepositoryRead(db *gorm.DB, ctx context.Context, kind NativeWikiNamespaceD1Kind) (NativeWikiNamespaceD1Terminal, error) {
	if !kind.valid() {
		return nil, ErrNativeWikiNamespaceD1
	}
	active, err := NativeWikiNamespaceD1Selected(db, ctx)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, ErrNativeWikiNamespaceD1
	}
	if m, _ := ctx.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.enabled != nil {
		owner, ok := m.pool.(nativeEnabledD1Owner)
		if !ok {
			return nil, ErrNativeWikiNamespaceD1
		}
		view := db
		// The enabled root frame keeps the original fresh view issuance. A
		// fixed scalar child issued from the exact causal hook tx pins the hook
		// tx itself: a fresh Session would discard the live witness carrier.
		hookSelf := false
		if hookView, hookOK := NativeEnabledKnowledgeHookOf(db); hookOK && hookView.View != nil && hookView.Frame != db &&
			db.Statement != nil && db.Statement == hookView.Statement && db.Statement.DB == hookView.View &&
			db != hookView.View {
			hookSelf = true
		}
		if !hookSelf {
			view = db.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true})
		}
		t := &nativeD1Terminal{db: view, ctx: ctx, kind: kind, enabledOriginal: db, enabledPending: true}
		if plugin, ok := db.Config.Plugins[legacyReadGuardSetting].(*legacyReadGuardPlugin); ok && plugin != nil && plugin.nativeAfterQueryReady(db) {
			t.installation = plugin
		}
		if err := owner.NativeEnabledD1Issue(db, view, ctx, kind, t); err != nil {
			return nil, err
		}
		t.enabledPending = false
		return t, nil
	}
	view := db.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true})
	return &nativeD1Terminal{db: view, ctx: ctx, kind: kind}, nil
}

type nativeEnabledKnowledgeHookOwner interface {
	NativeEnabledKnowledgeHookEnter(db *gorm.DB, buffer any, expected NativeEnabledKnowledgeHookExpectation) error
	NativeEnabledKnowledgeHookExit(db *gorm.DB, buffer any, expected NativeEnabledKnowledgeHookExpectation, cause error) error
}

type nativeEnabledKnowledgeBaseHookOwner interface {
	NativeEnabledKnowledgeBaseHookEnter(db *gorm.DB, buffer *KnowledgeBase, expected NativeEnabledKnowledgeHookExpectation) error
	NativeEnabledKnowledgeBaseHookExit(db *gorm.DB, buffer *KnowledgeBase, expected NativeEnabledKnowledgeHookExpectation, cause error) error
}

func (t *nativeD1Terminal) pool() (nativeNamespaceNLifecyclePool, *gorm.DB, error) {
	if t == nil || t.db == nil || t.db.Config == nil || t.db.Statement == nil {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	db := t.db
	var owner nativeNamespaceNLifecyclePool
	if nativeNamespaceExactPool(db.Statement.ConnPool) && db.ConnPool == db.Statement.ConnPool {
		owner, _ = db.Statement.ConnPool.(nativeNamespaceNLifecyclePool)
	}
	if owner == nil {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	if t.ctx == nil || db.Statement.Context != t.ctx || !t.kind.valid() {
		return owner, db, ErrNativeWikiNamespaceD1
	}
	if t.enabledOriginal != nil {
		issued, ok := owner.(nativeEnabledD1Owner)
		if !ok {
			return nil, nil, ErrNativeWikiNamespaceD1
		}
		if err := issued.NativeEnabledD1Issue(t.enabledOriginal, db, t.ctx, t.kind, t); err != nil {
			return nil, nil, err
		}
	}
	if err := t.ctx.Err(); err != nil {
		return owner, db, err
	}
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return owner, db, err
	}
	if selected.protocol != NativeWikiNamespaceProtocolN || selected.n != owner {
		return owner, db, ErrNativeWikiNamespaceD1
	}
	m, ok := t.ctx.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || !m.d1.valid() || m.pool != owner {
		return owner, db, ErrNativeWikiNamespaceD1
	}
	return owner, db, nil
}

// The terminal methods deliberately route every identifiable call through the
// owner pool methods. Local pre-checks never replace owner poison/error
// handling; the pool validates the armed consumer, current call, phase, kind,
// ordinal and reservation under its own lock. Supplied operational causes are
// preserved with errors.Join.
func (t *nativeD1Terminal) HeaderBegin() error {
	pool, db, err := t.pool()
	if err != nil {
		if pool != nil && db != nil {
			return errors.Join(err, pool.NativeWikiNamespaceD1HeaderBegin(db, t.kind))
		}
		return err
	}
	return pool.NativeWikiNamespaceD1HeaderBegin(db, t.kind)
}

func (t *nativeD1Terminal) HeaderDone(header NativeWikiNamespaceD1Header, cause error) (NativeWikiNamespaceD1Predicate, error) {
	pool, db, err := t.pool()
	if err != nil {
		if pool != nil && db != nil {
			predicate, poolErr := pool.NativeWikiNamespaceD1HeaderDone(db, header, errors.Join(cause, err))
			return predicate, errors.Join(cause, err, poolErr)
		}
		return NativeWikiNamespaceD1Predicate{}, errors.Join(cause, err)
	}
	predicate, poolErr := pool.NativeWikiNamespaceD1HeaderDone(db, header, cause)
	return predicate, poolErr
}

func (t *nativeD1Terminal) MaterialBegin(predicate NativeWikiNamespaceD1Predicate) error {
	if !t.tenantBoundBeforeMaterial() {
		return ErrNativeWikiNamespaceD1
	}
	pool, db, err := t.pool()
	if err != nil {
		if pool != nil && db != nil {
			return errors.Join(err, pool.NativeWikiNamespaceD1MaterialBegin(db, predicate))
		}
		return err
	}
	return pool.NativeWikiNamespaceD1MaterialBegin(db, predicate)
}

func (t *nativeD1Terminal) MaterialDone(cause error) error {
	pool, db, err := t.pool()
	if err != nil {
		if pool != nil && db != nil {
			return errors.Join(cause, err, pool.NativeWikiNamespaceD1MaterialDone(db, t.kind, errors.Join(cause, err)))
		}
		return errors.Join(cause, err)
	}
	return pool.NativeWikiNamespaceD1MaterialDone(db, t.kind, cause)
}

// EnrollNativeWikiNamespaceND1Context marks the existing N enrollment with the
// private D1 phase. The selector remains exactly protocol N; an unmarked N
// context stays byte-for-byte on the original branch.
func EnrollNativeWikiNamespaceND1Context(ctx context.Context, i *NativeWikiKBGuardInventory, phase NativeWikiNamespaceD1Phase) (context.Context, error) {
	if !phase.valid() {
		return nil, ErrNativeWikiNamespaceD1
	}
	enrolled, err := EnrollNativeWikiNamespaceNContext(ctx, i)
	if err != nil {
		return nil, err
	}
	m, ok := enrolled.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.d1 != 0 {
		return nil, ErrNativeWikiNamespaceD1
	}
	m.d1 = phase
	return enrolled, nil
}

// Check only the phase of the existing authenticated enrollment. This pure
// comparison exposes no owner, pool, context, read or source authority.
func CheckNativeWikiNamespaceD1Phase(db *gorm.DB, phase NativeWikiNamespaceD1Phase) error {
	if db == nil || db.Statement == nil || db.Statement.Context == nil || !phase.valid() {
		return ErrNativeWikiNamespaceD1
	}
	m, ok := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.d1 != phase || m.pool == nil || !nativeNamespaceExactPool(db.Statement.ConnPool) || any(m.pool) != any(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}
