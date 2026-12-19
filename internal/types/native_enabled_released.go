package types

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

// Enabled-only released observation validation sub-mode.
//
// The original CheckReleased contract (scratch union + PrivateKBOwner walk +
// CheckLegacyReadScope) runs after the fresh lease released the frame. On the
// enabled terminal it must run on the fresh lease's own bounded transaction
// instead of the original root handle. These types provide the exact sealed
// scratch token bound to the fresh lease marker, the original binding and the
// original+fork union; the pool's released admission accepts only this token.
type nativeEnabledReleasedToken struct {
	self       *nativeEnabledReleasedToken
	binding    *NativeDefaultLegacyObservationBinding
	union      nativeDefaultLegacyData
	scratch    *legacyReadScope
	frameCtx   context.Context
	mu         sync.Mutex
	generation uint64
	active     bool
	walkRoot   *gorm.DB
	issued     map[*gorm.DB]*nativeEnabledReleasedIssuedView
	witnesses  map[*gorm.DB]*nativeEnabledReleasedGuardWitness
	slots      uint16
	topCall    *gorm.DB
}

// Fixed causal stack-slot identifiers for released guard clone sites. Slot 0
// is never issued. Every other slot maps to one closed released kind: the
// two traversal-loop contexts and the fixed walk root carry kind 0.
const (
	releasedSlotWalkRoot uint8 = iota + 1
	releasedSlotDocumentLoop
	releasedSlotMetadataLoop
	releasedSlotAssets
	releasedSlotSource
	releasedSlotAlive
	releasedSlotInvalid
	releasedSlotDenied
	releasedSlotOwner
	releasedSlotPrivate
	releasedSlotHandoff
	releasedSlotHandoffBody
)

// Exported fixed slot identifiers (values only; no authority) for the
// nominal access admission grammar checks.
const (
	ReleasedSlotWalkRoot     = releasedSlotWalkRoot
	ReleasedSlotDocumentLoop = releasedSlotDocumentLoop
	ReleasedSlotMetadataLoop = releasedSlotMetadataLoop
)

func releasedSlotKind(slot uint8) (NativeWikiNamespaceD1Released, bool) {
	switch slot {
	case releasedSlotWalkRoot, releasedSlotDocumentLoop, releasedSlotMetadataLoop:
		return 0, true
	case releasedSlotAssets:
		return NativeWikiNamespaceD1ReleasedAssets, true
	case releasedSlotSource:
		return NativeWikiNamespaceD1ReleasedSource, true
	case releasedSlotAlive:
		return NativeWikiNamespaceD1ReleasedAlive, true
	case releasedSlotInvalid:
		return NativeWikiNamespaceD1ReleasedInvalid, true
	case releasedSlotDenied:
		return NativeWikiNamespaceD1ReleasedDenied, true
	case releasedSlotOwner:
		return NativeWikiNamespaceD1ReleasedOwner, true
	case releasedSlotPrivate:
		return NativeWikiNamespaceD1ReleasedPrivate, true
	case releasedSlotHandoff, releasedSlotHandoffBody:
		return NativeWikiNamespaceD1ReleasedHandoff, true
	}
	return 0, false
}

type nativeEnabledReleasedIssuedView struct {
	db, parent *gorm.DB
	kind       NativeWikiNamespaceD1Released
	slot       uint8
	parentSlot uint8
	generation uint64
	rootCausal bool
	admitted   bool
	token      *nativeEnabledReleasedToken
	config     *gorm.Config
	statement  *gorm.Statement
	ctx        context.Context
}

// nativeEnabledReleasedGuardWitness is the private one-use witness created
// only at a fixed guard clone site. It is never placed in a context or
// returned to callers; it transits once from the clone site to the nominal
// pool admission dispatch.
type nativeEnabledReleasedGuardWitness struct {
	parent, child *gorm.DB
	config        *gorm.Config
	statement     *gorm.Statement
	ctx           context.Context
	token         *nativeEnabledReleasedToken
	kind          NativeWikiNamespaceD1Released
	slot          uint8
	parentSlot    uint8
	generation    uint64
	rootCausal    bool
	used          bool
}

// NativeEnabledReleasedGuardWitness is the opaque one-use witness a fixed
// guard clone site hands to the pool's nominal admission dispatch. It exposes
// no API to create, register or fetch one.
type NativeEnabledReleasedGuardWitness struct {
	v *nativeEnabledReleasedGuardWitness
}

// Valid reports whether the witness is a genuine, already-consumed witness.
func (w NativeEnabledReleasedGuardWitness) Valid() bool {
	return w.v != nil && w.v.used
}

// Matches validates every bound field against the exact guard view and the
// active sealed token.
func (w NativeEnabledReleasedGuardWitness) Matches(db *gorm.DB, tok *NativeEnabledReleasedToken, kind NativeWikiNamespaceD1Released) bool {
	v := w.v
	if v == nil || !v.used || db == nil || tok == nil || v.token != tok || v.token.self != tok || v.child != db ||
		v.kind != kind || v.config == nil || db.Config != v.config || v.statement == nil || db.Statement != v.statement ||
		db.Statement == nil || db.Statement.Context != v.ctx || v.parent == nil || !tok.active || v.generation != tok.generation {
		return false
	}
	return true
}

// RootCausal reports whether the view descends causally from the per-walk
// root through only fixed traversal-loop hops.
func (w NativeEnabledReleasedGuardWitness) RootCausal() bool {
	return w.v != nil && w.v.rootCausal
}

// Slot returns the fixed clone-site identifier.
func (w NativeEnabledReleasedGuardWitness) Slot() uint8 {
	if w.v == nil {
		return 0
	}
	return w.v.slot
}

// ParentSlot returns the fixed clone-site identifier of the parent view.
func (w NativeEnabledReleasedGuardWitness) ParentSlot() uint8 {
	if w.v == nil {
		return 0
	}
	return w.v.parentSlot
}

// Kind returns the released guard kind the witness was issued for.
func (w NativeEnabledReleasedGuardWitness) Kind() NativeWikiNamespaceD1Released {
	if w.v == nil {
		return 0
	}
	return w.v.kind
}

// Generation returns the walk generation the witness was issued for.
func (w NativeEnabledReleasedGuardWitness) Generation() uint64 {
	if w.v == nil {
		return 0
	}
	return w.v.generation
}

// openNativeReleasedGuardView is the only constructor of a guard-derived
// view. parent must be an already issued view of the active walk; kind and
// slot must be a fixed closed pair. It derives the child exactly like the
// original guard clone site and records a one-use witness bound to parent,
// child, Config, Statement, context, token, kind and generation.
func openNativeReleasedGuardView(parent *gorm.DB, kind NativeWikiNamespaceD1Released, slot uint8) (*gorm.DB, error) {
	if parent == nil || parent.Statement == nil || parent.Statement.Context == nil || parent.Config == nil {
		return nil, ErrNativeWikiNamespaceD1
	}
	tok := NativeEnabledReleasedTokenOf(parent.Statement.Context)
	if tok == nil || tok.self != tok || !tok.active {
		return nil, ErrNativeWikiNamespaceD1
	}
	wantKind, ok := releasedSlotKind(slot)
	if !ok || slot == releasedSlotWalkRoot || wantKind != kind {
		return nil, ErrNativeWikiNamespaceD1
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active || len(tok.issued) >= 512 || len(tok.witnesses) >= 512 {
		return nil, ErrNativeWikiNamespaceD1
	}
	pin, ok := tok.issued[parent]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.config != parent.Config || !pin.rootCausal {
		return nil, ErrNativeWikiNamespaceD1
	}
	var child *gorm.DB
	switch slot {
	case releasedSlotDocumentLoop:
		parentCtx := parent.Statement.Context
		checkCtx := WithLegacyReadScope(parentCtx)
		if WikiVerifiedReadActive(parentCtx) {
			checkCtx = context.WithValue(parentCtx, wikiVerifiedReadKey{}, wikiVerifiedRead{})
		}
		child = parent.WithContext(checkCtx)
	case releasedSlotMetadataLoop:
		child = parent.WithContext(WithLegacyReadScope(parent.Statement.Context))
	default:
		child = parent.Session(&gorm.Session{NewDB: true, Context: parent.Statement.Context})
	}
	if child == nil || child == parent || child.Statement == nil || child.Config == nil || child.Statement.Context == nil || child.Statement.DB != child {
		return nil, ErrNativeWikiNamespaceD1
	}
	// Every issued view descends causally from the fixed walk root through
	// issued parent links; root causality is inherited from the issued parent.
	rootCausal := pin.rootCausal
	loop := slot == releasedSlotDocumentLoop || slot == releasedSlotMetadataLoop
	tok.issued[child] = &nativeEnabledReleasedIssuedView{db: child, parent: parent, kind: kind, slot: slot, parentSlot: pin.slot, generation: tok.generation, rootCausal: rootCausal, admitted: loop, token: tok, config: child.Config, statement: child.Statement, ctx: child.Statement.Context}
	tok.slots++
	tok.witnesses[child] = &nativeEnabledReleasedGuardWitness{parent: parent, child: child, config: child.Config, statement: child.Statement, ctx: child.Statement.Context, token: tok, kind: kind, slot: slot, parentSlot: pin.slot, generation: tok.generation, rootCausal: rootCausal}
	return child, nil
}

func releasedSlotKindOf(slot uint8) NativeWikiNamespaceD1Released {
	k, _ := releasedSlotKind(slot)
	return k
}

// takeReleasedGuardWitness consumes the one-use witness for the exact child
// view and kind.
func (t *nativeEnabledReleasedToken) takeReleasedGuardWitness(db *gorm.DB, kind NativeWikiNamespaceD1Released) (NativeEnabledReleasedGuardWitness, bool) {
	if t == nil || t.self != t || db == nil || db.Statement == nil || db.Statement.Context == nil {
		return NativeEnabledReleasedGuardWitness{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return NativeEnabledReleasedGuardWitness{}, false
	}
	w, ok := t.witnesses[db]
	if !ok || w == nil || w.used || w.kind != kind || w.token != t || w.generation != t.generation ||
		w.child != db || db.Config != w.config || db.Statement != w.statement || db.Statement.Context != w.ctx {
		return NativeEnabledReleasedGuardWitness{}, false
	}
	w.used = true
	delete(t.witnesses, db)
	return NativeEnabledReleasedGuardWitness{v: w}, true
}

// releasedIssuedView reports whether db is an exact already-issued view of
// the active enabled released walk. It returns released=false for ordinary
// contexts.
func releasedIssuedView(db *gorm.DB) (tok *nativeEnabledReleasedToken, issued bool, released bool) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, false, false
	}
	tok = NativeEnabledReleasedTokenOf(db.Statement.Context)
	if tok == nil || tok.self != tok {
		return nil, false, false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active {
		return tok, false, true
	}
	pin, ok := tok.issued[db]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation ||
		pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return tok, false, true
	}
	return tok, true, true
}

// nativeReleasedWalkDB derives the exact guard view for a released guard
// body from the caller's already-issued parent view through the private
// protocol. A caller DB that is not an issued view is refused before any
// child is created. Ordinary (non-released) contexts return (nil, false, nil).
func nativeReleasedWalkDB(db *gorm.DB, slot uint8, kind NativeWikiNamespaceD1Released) (*gorm.DB, bool, error) {
	_, issued, released := releasedIssuedView(db)
	if !released {
		return nil, false, nil
	}
	if !issued {
		return nil, true, ErrNativeWikiNamespaceD1
	}
	child, err := openNativeReleasedGuardView(db, kind, slot)
	if err != nil {
		return nil, true, err
	}
	if slot != releasedSlotHandoffBody {
		if err := admitNativeReleasedGuard(child, kind); err != nil {
			return nil, true, err
		}
	}
	return child, true, nil
}

// rebindIssuedView updates the recorded context of an already issued view
// after released-call admission binds the view Statement to the live call
// context. Private: only fixed issuance callers inside package types invoke it.
func (t *nativeEnabledReleasedToken) rebindIssuedView(db *gorm.DB) bool {
	if t == nil || t.self != t || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return false
	}
	pin, ok := t.issued[db]
	if !ok || pin == nil || pin.token != t || pin.generation != t.generation || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return false
	}
	pin.ctx = db.Statement.Context
	return true
}

// admitsTopLevelChild is private: validates an issued view against the fixed
// walk-root/loop parent rule and consumes the single top-level slot.
func (t *nativeEnabledReleasedToken) admitsTopLevelChild(db *gorm.DB, kind NativeWikiNamespaceD1Released) bool {
	if t == nil || t.self != t || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active || t.topCall != nil {
		return false
	}
	pin, ok := t.issued[db]
	if !ok || pin == nil || pin.token != t || pin.generation != t.generation || pin.kind != kind || pin.admitted ||
		pin.parent == nil || !pin.rootCausal || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return false
	}
	parentPin, ok := t.issued[pin.parent]
	if !ok || parentPin == nil || parentPin.token != t || parentPin.generation != t.generation || !parentPin.admitted {
		return false
	}
	rootDirect := pin.parent == t.walkRoot || (parentPin.kind == 0 && parentPin.parent == t.walkRoot && (parentPin.slot == releasedSlotDocumentLoop || parentPin.slot == releasedSlotMetadataLoop))
	if !rootDirect {
		return false
	}
	pin.admitted = true
	t.topCall = db
	return true
}

// admitsNestedChild is private: validates an issued child view derived from
// an admitted parent view of parentKind (or a walk-root/loop parent when
// parentKind is 0).
func (t *nativeEnabledReleasedToken) admitsNestedChild(db *gorm.DB, kind, parentKind NativeWikiNamespaceD1Released) bool {
	if t == nil || t.self != t || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return false
	}
	pin, ok := t.issued[db]
	if !ok || pin == nil || pin.token != t || pin.generation != t.generation || pin.kind != kind || pin.admitted ||
		pin.parent == nil || !pin.rootCausal || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return false
	}
	parentPin, ok := t.issued[pin.parent]
	if !ok || parentPin == nil || parentPin.token != t || parentPin.generation != t.generation || !parentPin.admitted {
		return false
	}
	rootOrLoopParent := parentKind == 0 || (parentPin.kind == 0 && parentPin.parent == t.walkRoot && (parentPin.slot == releasedSlotDocumentLoop || parentPin.slot == releasedSlotMetadataLoop))
	if !rootOrLoopParent && parentPin.kind != parentKind {
		return false
	}
	pin.admitted = true
	return true
}

// admitsBodyView is private: records the single released guard body view
// derived from an admitted call view of the same kind.
func (t *nativeEnabledReleasedToken) admitsBodyView(db *gorm.DB, kind NativeWikiNamespaceD1Released) bool {
	if t == nil || t.self != t || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return false
	}
	pin, ok := t.issued[db]
	if !ok || pin == nil || pin.token != t || pin.generation != t.generation || pin.kind != kind || pin.admitted ||
		pin.parent == nil || !pin.rootCausal || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return false
	}
	parentPin, ok := t.issued[pin.parent]
	if !ok || parentPin == nil || parentPin.token != t || parentPin.generation != t.generation || !parentPin.admitted || parentPin.kind != kind {
		return false
	}
	pin.admitted = true
	return true
}

func (t *nativeEnabledReleasedToken) finishTopCall(db *gorm.DB) {
	if t == nil || t.self != t {
		return
	}
	t.mu.Lock()
	if t.topCall == db {
		t.topCall = nil
	}
	t.mu.Unlock()
}

// releasedGuardViewAdmitted verifies that db is an exact issued view of kind
// that already passed the nominal witness admission. It never consumes one.
func releasedGuardViewAdmitted(db *gorm.DB, kind NativeWikiNamespaceD1Released) error {
	tok, issued, released := releasedIssuedView(db)
	if !released || tok == nil || !issued {
		return ErrNativeWikiNamespaceD1
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	pin, ok := tok.issued[db]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.kind != kind || !pin.admitted || pin.parent == nil {
		return ErrNativeWikiNamespaceD1
	}
	if _, already := tok.witnesses[db]; already {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

// admitNativeReleasedGuard consumes the one-use witness for an issued guard
// view and requires the nominal pool admission dispatch.
func admitNativeReleasedGuard(db *gorm.DB, kind NativeWikiNamespaceD1Released) error {
	tok, issued, released := releasedIssuedView(db)
	if !released {
		return nil
	}
	if tok == nil || !issued {
		return ErrNativeWikiNamespaceD1
	}
	w, ok := tok.takeReleasedGuardWitness(db, kind)
	if !ok {
		return ErrNativeWikiNamespaceD1
	}
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.pool == nil || !nativeNamespaceExactPool(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool {
		return ErrNativeWikiNamespaceD1
	}
	admit, ok := m.pool.(interface {
		NativeEnabledD1AdmitGuardView(*gorm.DB, NativeWikiNamespaceD1Released, NativeEnabledReleasedGuardWitness) error
	})
	if !ok {
		return ErrNativeWikiNamespaceD1
	}
	return admit.NativeEnabledD1AdmitGuardView(db, kind, w)
}

func admitNativeReleasedBodyView(db *gorm.DB, kind NativeWikiNamespaceD1Released) error {
	tok, issued, released := releasedIssuedView(db)
	if !released || tok == nil || !issued {
		return ErrNativeWikiNamespaceD1
	}
	w, ok := tok.takeReleasedGuardWitness(db, kind)
	if !ok {
		return ErrNativeWikiNamespaceD1
	}
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.pool == nil || !nativeNamespaceExactPool(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool {
		return ErrNativeWikiNamespaceD1
	}
	admit, ok := m.pool.(interface {
		NativeEnabledD1AdmitBodyView(*gorm.DB, NativeWikiNamespaceD1Released, NativeEnabledReleasedGuardWitness) error
	})
	if !ok {
		return ErrNativeWikiNamespaceD1
	}
	return admit.NativeEnabledD1AdmitBodyView(db, kind, w)
}

// initReleasedWalk binds the token to its exact per-walk root guard view
// (`check`), called once by CheckNativeEnabledReleased.
func (t *nativeEnabledReleasedToken) initReleasedWalk(root *gorm.DB) error {
	if t == nil || t.self != t || t.binding == nil || root == nil || root.Statement == nil || root.Config == nil || root.Statement.Context == nil {
		return ErrNativeWikiNamespaceD1
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active {
		return ErrNativeWikiNamespaceD1
	}
	t.active = true
	t.generation++
	t.walkRoot = root
	t.topCall = nil
	t.issued = map[*gorm.DB]*nativeEnabledReleasedIssuedView{root: {db: root, kind: 0, slot: releasedSlotWalkRoot, parentSlot: 0, generation: t.generation, rootCausal: true, admitted: true, token: t, config: root.Config, statement: root.Statement, ctx: root.Statement.Context}}
	t.witnesses = map[*gorm.DB]*nativeEnabledReleasedGuardWitness{}
	return nil
}

func (t *nativeEnabledReleasedToken) endReleasedWalk() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.active, t.walkRoot, t.issued, t.witnesses, t.topCall = false, nil, nil, nil, nil
	t.mu.Unlock()
}

// Fixed package-level validation functions for the nominal access owner. They
// accept the actual caller DB/token/kind and return only booleans/scalars,
// never a DB, context or parent handle, and never register a caller-provided
// view; issued-view/witness state remains private to package types.

// ReleasedTokenBinds reports whether tok was built for the exact binding.
func ReleasedTokenBinds(tok *NativeEnabledReleasedToken, b *NativeDefaultLegacyObservationBinding) bool {
	return tok != nil && tok.self == tok && b != nil && tok.binding == b
}

// ReleasedGuardViewState returns fixed scalar issuance facts for db, which
// must be an exact issued view of the active walk. ok=false for any other DB.
func ReleasedGuardViewState(tok *NativeEnabledReleasedToken, db *gorm.DB) (parentSlot, slot uint8, rootCausal, admitted bool, generation uint64, ok bool) {
	if tok == nil || tok.self != tok || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return 0, 0, false, false, 0, false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active {
		return 0, 0, false, false, 0, false
	}
	pin, exists := tok.issued[db]
	if !exists || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return 0, 0, false, false, 0, false
	}
	return pin.parentSlot, pin.slot, pin.rootCausal, pin.admitted, pin.generation, true
}

// ReleasedGuardWitnessParentIssued checks the witness parent is an issued
// admitted view whose slot equals the witness's recorded parent slot.
func ReleasedGuardWitnessParentIssued(witness NativeEnabledReleasedGuardWitness, tok *NativeEnabledReleasedToken) bool {
	if tok == nil || tok.self != tok || witness.v == nil || witness.v.parent == nil {
		return false
	}
	return releasedParentAdmitted(tok, witness.v.parent, witness.v.parentSlot, 0, false)
}

func releasedParentAdmitted(tok *nativeEnabledReleasedToken, parent *gorm.DB, wantSlot uint8, wantKind NativeWikiNamespaceD1Released, requireKind bool) bool {
	if tok == nil || parent == nil {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active {
		return false
	}
	pin, ok := tok.issued[parent]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation || !pin.admitted || pin.slot != wantSlot {
		return false
	}
	if requireKind && pin.kind != wantKind {
		return false
	}
	return true
}

// ReleasedGuardWitnessFromRootOrLoop reports whether the witness parent is
// the fixed walk root or a fixed traversal-loop view derived directly from it.
func ReleasedGuardWitnessFromRootOrLoop(witness NativeEnabledReleasedGuardWitness, tok *NativeEnabledReleasedToken) bool {
	if tok == nil || tok.self != tok || witness.v == nil || witness.v.parent == nil {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active || tok.walkRoot == nil {
		return false
	}
	parent := witness.v.parent
	if parent == tok.walkRoot {
		return true
	}
	pin, ok := tok.issued[parent]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.kind != 0 || pin.parent != tok.walkRoot {
		return false
	}
	return pin.slot == releasedSlotDocumentLoop || pin.slot == releasedSlotMetadataLoop
}

// ReleasedGuardWitnessParentIsKindSlot checks the witness parent is an
// admitted issued view of exactly parentKind and parentSlot.
func ReleasedGuardWitnessParentIsKindSlot(witness NativeEnabledReleasedGuardWitness, tok *NativeEnabledReleasedToken, parentKind NativeWikiNamespaceD1Released, parentSlot uint8) bool {
	if tok == nil || tok.self != tok || witness.v == nil || witness.v.parent == nil {
		return false
	}
	return releasedParentAdmitted(tok, witness.v.parent, parentSlot, parentKind, true)
}

// ReleasedGuardRootExists reports whether an issued walk root is active.
func ReleasedGuardRootExists(tok *NativeEnabledReleasedToken) bool {
	if tok == nil || tok.self != tok {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	return tok.active && tok.walkRoot != nil && tok.issued[tok.walkRoot] != nil
}

// ReleasedGuardWalkRootIs reports whether db is the exact fixed walk root view.
func ReleasedGuardWalkRootIs(tok *NativeEnabledReleasedToken, db *gorm.DB) bool {
	if tok == nil || tok.self != tok || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active || tok.walkRoot == nil || db != tok.walkRoot {
		return false
	}
	pin, ok := tok.issued[db]
	return ok && pin != nil && pin.token == tok && pin.generation == tok.generation && pin.config == db.Config && pin.statement == db.Statement && db.Statement.DB == db
}

// ReleasedGuardViewFromRootOrLoop reports whether db is an issued view derived
// directly from the walk root or from a fixed walk-root traversal-loop view.
func ReleasedGuardViewFromRootOrLoop(tok *NativeEnabledReleasedToken, db *gorm.DB) bool {
	if tok == nil || tok.self != tok || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active {
		return false
	}
	pin, exists := tok.issued[db]
	if !exists || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db || !pin.rootCausal {
		return false
	}
	if db == tok.walkRoot {
		return true
	}
	if pin.parent == tok.walkRoot {
		return true
	}
	parentPin := tok.issued[pin.parent]
	if parentPin == nil || parentPin.parent != tok.walkRoot || parentPin.kind != 0 {
		return false
	}
	return parentPin.slot == releasedSlotDocumentLoop || parentPin.slot == releasedSlotMetadataLoop
}

// ReleasedGuardViewValid reports whether db is an exact issued view already
// admitted for this active call's kind and generation.
func ReleasedGuardViewValid(tok *NativeEnabledReleasedToken, db *gorm.DB, kind NativeWikiNamespaceD1Released, generation uint64) bool {
	if tok == nil || tok.self != tok || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active || generation != tok.generation {
		return false
	}
	pin, ok := tok.issued[db]
	if !ok || pin == nil || pin.token != tok || pin.generation != tok.generation || pin.config != db.Config || pin.statement != db.Statement || db.Statement.DB != db {
		return false
	}
	return pin.admitted && pin.kind == kind
}

// ReleasedCallViewValid reports whether db is an issued guard view admitted
// for an active released call of kind. It returns scalar facts plus an
// opaque call-view handle (opaque to callers; never a DB) only for comparison
// with the same DB by the owner.
func ReleasedCallViewValid(tok *NativeEnabledReleasedToken, db *gorm.DB, kind NativeWikiNamespaceD1Released, generation uint64) bool {
	return ReleasedGuardViewValid(tok, db, kind, generation)
}

// ReleasedTokenAdmitTopLevel performs the nominal top-level witness admission:
// the concrete witness bound to an issued view of kind must validate and pass
// the fixed parent/loop grammar before the single top-level slot is claimed.
func ReleasedTokenAdmitTopLevel(tok *NativeEnabledReleasedToken, db *gorm.DB, kind NativeWikiNamespaceD1Released, witness NativeEnabledReleasedGuardWitness) (parentSlot, slot uint8, rootCausal bool, generation uint64, ok bool) {
	if tok == nil || tok.self != tok || !witness.Matches(db, tok, kind) || witness.Kind() != kind {
		return 0, 0, false, 0, false
	}
	parentSlot, slot, rootCausal, _, generation, stOK := ReleasedGuardViewState(tok, db)
	if !stOK || !tok.admitsTopLevelChild(db, kind) {
		return 0, 0, false, 0, false
	}
	return parentSlot, slot, rootCausal, generation, true
}

// ReleasedTokenAdmitNested performs the nominal nested witness admission.
func ReleasedTokenAdmitNested(tok *NativeEnabledReleasedToken, db *gorm.DB, kind, parentKind NativeWikiNamespaceD1Released, witness NativeEnabledReleasedGuardWitness) (parentSlot, slot uint8, rootCausal bool, generation uint64, ok bool) {
	if tok == nil || tok.self != tok || !witness.Matches(db, tok, kind) || witness.Kind() != kind {
		return 0, 0, false, 0, false
	}
	parentSlot, slot, rootCausal, _, generation, stOK := ReleasedGuardViewState(tok, db)
	if !stOK || !tok.admitsNestedChild(db, kind, parentKind) {
		return 0, 0, false, 0, false
	}
	return parentSlot, slot, rootCausal, generation, true
}

// ReleasedTokenAdmitBody performs the nominal guard body-view admission.
func ReleasedTokenAdmitBody(tok *NativeEnabledReleasedToken, db *gorm.DB, kind NativeWikiNamespaceD1Released, witness NativeEnabledReleasedGuardWitness) bool {
	if tok == nil || tok.self != tok || !witness.Matches(db, tok, kind) || witness.Kind() != kind {
		return false
	}
	return tok.admitsBodyView(db, kind)
}

// ReleasedTokenRebindCallView binds an admitted issued view to its live call
// context after call creation; it never issues or registers a view.
func ReleasedTokenRebindCallView(tok *NativeEnabledReleasedToken, db *gorm.DB) bool {
	return tok.rebindIssuedView(db)
}

// ReleasedTokenFinishTopCall releases the single top-level call slot.
func ReleasedTokenFinishTopCall(tok *NativeEnabledReleasedToken, db *gorm.DB) {
	tok.finishTopCall(db)
}

// ReleasedTokenActiveGeneration returns the active generation scalar.
func ReleasedTokenActiveGeneration(tok *NativeEnabledReleasedToken) uint64 {
	if tok == nil || tok.self != tok {
		return 0
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	if !tok.active {
		return 0
	}
	return tok.generation
}

// ReleasedGuardWitnessMatches reports whether the one-use witness is bound to
// the exact view/token/kind and its own generation matches the active walk.
func ReleasedGuardWitnessMatches(witness NativeEnabledReleasedGuardWitness, tok *NativeEnabledReleasedToken, db *gorm.DB, kind NativeWikiNamespaceD1Released) bool {
	if tok == nil || tok.self != tok || db == nil || witness.Kind() != kind {
		return false
	}
	if !witness.Matches(db, tok, kind) {
		return false
	}
	tok.mu.Lock()
	defer tok.mu.Unlock()
	return tok.active && witness.Generation() == tok.generation
}

type nativeEnabledReleasedTokenKey struct{}

// NativeEnabledReleasedToken is the sealed released-scratch identity. It
// carries no authority and is not reusable outside the exact fresh lease walk.
type NativeEnabledReleasedToken = nativeEnabledReleasedToken

// BuildNativeEnabledReleasedContext prepares the exact original+fork union
// scratch context for the released walk on the fresh enabled lease frame. The
// original context must carry the binding's original legacy scope; the fresh
// frame must be the enrolled enabled frame (PhaseFrame, no released marker
// yet). It never mutates the original observations.
func BuildNativeEnabledReleasedContext(frame *gorm.DB, original context.Context, b *NativeDefaultLegacyObservationBinding) (context.Context, *NativeEnabledReleasedToken, error) {
	if frame == nil || frame.Statement == nil || frame.Statement.Context == nil || original == nil || b == nil || b.original == nil || b.fork == nil {
		return nil, nil, ErrLegacySourceRestricted
	}
	if original.Value(legacyReadScopeContextKey) != b.original {
		return nil, nil, ErrLegacySourceRestricted
	}
	if err := b.Check(); err != nil {
		return nil, nil, err
	}
	frameCtx := frame.Statement.Context
	m, ok := frameCtx.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.enabled == nil || m.pool == nil || m.d1Released != nil || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	b.fork.mu.Lock()
	fork := b.fork.nativeDefaultDataLocked()
	bad := b.fork.assetConflict || b.fork.excluded
	b.fork.mu.Unlock()
	if bad {
		return nil, nil, ErrLegacySourceRestricted
	}
	union, err := nativeDefaultUnion(b.originalData, fork)
	if err != nil {
		return nil, nil, err
	}
	if len(union.wiki) != 0 {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	scratch := union.scope()
	tok := &nativeEnabledReleasedToken{binding: b, union: union, scratch: scratch, frameCtx: frameCtx}
	tok.self = tok
	ctx := context.WithValue(frameCtx, legacyReadScopeContextKey, scratch)
	ctx = context.WithValue(ctx, nativeEnabledReleasedTokenKey{}, tok)
	return ctx, tok, nil
}

// BuildNativeEnabledReleasedContextWithPlan is the only enabled walk builder
// that allocates. It consumes the sealed copy plan and materializes the exact
// original+fork union snapshot while holding the owners' locks (plan
// verification, union clone and scratch derivation all under the same locked
// window in CloneUnderPlan); no fresh separate snapshot is taken after
// validation. The union's affected identities are verified against the
// expected bound before any scratch/union list allocation.
func BuildNativeEnabledReleasedContextWithPlan(frame *gorm.DB, original context.Context, b *NativeDefaultLegacyObservationBinding, plan *NativeDefaultLegacyCopyPlan) (context.Context, *NativeEnabledReleasedToken, error) {
	if frame == nil || frame.Statement == nil || frame.Statement.Context == nil || original == nil || b == nil || b.original == nil || b.fork == nil || plan == nil {
		return nil, nil, ErrLegacySourceRestricted
	}
	if original.Value(legacyReadScopeContextKey) != b.original {
		return nil, nil, ErrLegacySourceRestricted
	}
	if err := b.Check(); err != nil {
		return nil, nil, err
	}
	frameCtx := frame.Statement.Context
	m, ok := frameCtx.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.enabled == nil || m.pool == nil || m.d1Released != nil || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return nil, nil, ErrNativeWikiNamespaceD1
	}
	union, err := b.CloneUnderPlan(plan)
	if err != nil {
		return nil, nil, err
	}
	scratch := union.scope()
	tok := &nativeEnabledReleasedToken{binding: b, union: union, scratch: scratch, frameCtx: frameCtx}
	tok.self = tok
	ctx := context.WithValue(frameCtx, legacyReadScopeContextKey, scratch)
	ctx = context.WithValue(ctx, nativeEnabledReleasedTokenKey{}, tok)
	return ctx, tok, nil
}

// NativeEnabledReleasedTokenOf returns the sealed released token on ctx, or
// nil when ctx is not an enabled released scratch context.
func NativeEnabledReleasedTokenOf(ctx context.Context) *NativeEnabledReleasedToken {
	if ctx == nil {
		return nil
	}
	tok, _ := ctx.Value(nativeEnabledReleasedTokenKey{}).(*nativeEnabledReleasedToken)
	return tok
}

// NativeEnabledReleasedTokenMatches reports whether tok was produced for the
// exact binding and frame context (pointer identity only, never values).
func NativeEnabledReleasedTokenMatches(tok *NativeEnabledReleasedToken, b *NativeDefaultLegacyObservationBinding, frameCtx context.Context) bool {
	return tok != nil && tok.self == tok && b != nil && tok.binding == b && tok.frameCtx == frameCtx && tok.scratch != nil
}

// CheckNativeEnabledReleased runs the original released walk (PrivateKBOwner
// loop, CheckLegacyReadScope and b.Check) against the fresh enabled lease
// frame using ctx produced by BuildNativeEnabledReleasedContext. Every guard
// query inside is admitted only through a view issued by the private guard
// clone protocol on the sealed token; the original root is never used and the
// original observations are never written.
func CheckNativeEnabledReleased(frame *gorm.DB, ctx context.Context, b *NativeDefaultLegacyObservationBinding) error {
	if frame == nil || frame.Statement == nil || frame.Statement.Context == nil || ctx == nil || b == nil {
		return ErrLegacySourceRestricted
	}
	tok := NativeEnabledReleasedTokenOf(ctx)
	if !NativeEnabledReleasedTokenMatches(tok, b, frame.Statement.Context) || ctx.Value(legacyReadScopeContextKey) != tok.scratch {
		return ErrNativeWikiNamespaceD1
	}
	if err := b.Check(); err != nil {
		return err
	}
	if len(tok.union.wiki) != 0 {
		return ErrNativeWikiNamespaceD1
	}
	if err := checkNativeEnabledReleasedMarker(frame.Statement.Context, tok); err != nil {
		return err
	}
	m, _ := frame.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	copy := *m
	copy.legacy, copy.d1Origin, copy.d1Released, copy.d1ReleasedData = tok.scratch, m, b, &tok.union
	checkContext := context.WithValue(frame.Statement.Context, legacyReadScopeContextKey, tok.scratch)
	checkContext = context.WithValue(checkContext, nativeNContextKey{}, &copy)
	checkContext = context.WithValue(checkContext, nativeEnabledReleasedTokenKey{}, tok)
	check := frame.WithContext(checkContext)
	if err := tok.initReleasedWalk(check); err != nil {
		return err
	}

	defer tok.endReleasedWalk()
	for key, binding := range tok.union.bindings {
		if key.Kind == NativeWikiNamespaceNKBRecord || key.Kind == NativeWikiNamespaceNPrivateRecord {
			owner, err := PrivateKBOwner(check, binding.KB)
			if err != nil {
				return err
			}
			if owner != binding.Owner {
				return ErrAssetTaskSuperseded
			}
		}
	}
	if err := CheckLegacyReadScope(check); err != nil {
		return err
	}
	return b.Check()
}

func checkNativeEnabledReleasedMarker(frameCtx context.Context, tok *NativeEnabledReleasedToken) error {
	m, _ := frameCtx.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.enabled == nil || m.pool == nil || m.d1Released != nil || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

// nativeEnabledReleasedMarkerOK reports whether a copied N marker is an
// enabled released-scratch marker for the exact token on ctx. Ordinary
// (non-enabled) markers keep their separate Prefix/Fresh requirement.
func nativeEnabledReleasedMarkerOK(ctx context.Context, m, carrier *nativeNMarker) bool {
	if m == nil || carrier == nil || m.enabled == nil || m.d1Released == nil || m.d1Origin != carrier || m.d1 != NativeWikiNamespaceD1PhaseFrame {
		return false
	}
	return NativeEnabledReleasedTokenOf(ctx) != nil
}

// releasedExpectedKBs returns the exact KB identity set of the released
// scratch union after enforcing the frozen affected/byte ceilings BEFORE any
// comparison or list allocation.
func releasedExpectedKBs(tok *NativeEnabledReleasedToken) (map[string]struct{}, bool) {
	if tok == nil || tok.scratch == nil {
		return nil, false
	}
	// Non-allocating bounds pass first: reject >4096 entries, over-long IDs
	// and over-budget bytes BEFORE any slice or map allocation.
	tok.scratch.mu.Lock()
	n := len(tok.scratch.kb)
	var bytes uint64
	ok := n <= 4096
	if ok {
		for id := range tok.scratch.kb {
			if len(id) == 0 || len(id) > 256 {
				ok = false
				break
			}
			bytes += uint64(len(id))
			if bytes > 32<<20 {
				ok = false
				break
			}
		}
	}
	if !ok {
		tok.scratch.mu.Unlock()
		return nil, false
	}
	ids := make([]string, 0, n)
	for id := range tok.scratch.kb {
		ids = append(ids, id)
	}
	tok.scratch.mu.Unlock()
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, true
}

func stringSliceArg(arg any) ([]string, bool) {
	switch v := arg.(type) {
	case []string:
		return v, true
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out[i] = s
		}
		return out, true
	}
	return nil, false
}

// releasedExactIDSet reports whether ids is a duplicate-free exact permutation
// of expected, within the frozen 4096/256 ceilings.
func releasedExactIDSet(ids []string, expected map[string]struct{}) bool {
	if len(ids) > 4096 || len(ids) != len(expected) {
		return false
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if len(id) == 0 || len(id) > 256 {
			return false
		}
		if _, ok := expected[id]; !ok {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return len(seen) == len(expected)
}

// releasedFlatExactIDSet reports whether the flat scalar args (GORM's
// expanded placeholder values) form the exact expected ID set, within the
// frozen 4096/256 ceilings and without duplicate entries.
func releasedFlatExactIDSet(args []any, expected map[string]struct{}) bool {
	if len(args) != len(expected) || len(args) > 4096 {
		return false
	}
	seen := make(map[string]struct{}, len(args))
	for _, arg := range args {
		id, ok := arg.(string)
		if !ok || len(id) == 0 || len(id) > 256 {
			return false
		}
		if _, ok := expected[id]; !ok {
			return false
		}
		if _, dup := seen[id]; dup {
			return false
		}
		seen[id] = struct{}{}
	}
	return len(seen) == len(expected)
}

// CheckNativeEnabledReleasedScalar authenticates the exact fixed scalar EXISTS
// body of the three released scalar kinds (Alive/Invalid/Denied) before the
// driver call, including the bound argument values. These bodies project a
// single numeric 0/1 row with no variable material; the pool admission
// pre-reserves the fixed 1024+64+8 raw / 1 row and 256 encoded bytes. Exact
// SQL text and the bound identities are compared against the original bodies
// and the released call's own id/kb/union set; any other SQL or mismatched
// identity is refused.
func CheckNativeEnabledReleasedScalar(tok *NativeEnabledReleasedToken, kind NativeWikiNamespaceD1Released, id, kb string, query string, args []any) bool {
	inList := func(n int) string {
		if n <= 0 || n > 4096 {
			return ""
		}
		out := make([]byte, 0, 2*n-1)
		for i := 0; i < n; i++ {
			if i > 0 {
				out = append(out, ',')
			}
			out = append(out, '?')
		}
		return string(out)
	}
	if tok == nil {
		return false
	}
	switch kind {
	case NativeWikiNamespaceD1ReleasedAlive:
		if len(args) != 1 {
			return false
		}
		v, ok := args[0].(string)
		if !ok || v != kb || len(kb) == 0 || len(kb) > 256 {
			return false
		}
		return query == `SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id=? AND deleted_at IS NULL)`
	case NativeWikiNamespaceD1ReleasedInvalid:
		// GORM expands `IN ?` with a []string into one placeholder per element,
		// so QueryContext receives the flat scalar IDs as separate args.
		expected, ok := releasedExpectedKBs(tok)
		if !ok || !releasedFlatExactIDSet(args, expected) {
			return false
		}
		const head = `SELECT EXISTS(SELECT 1 FROM (
 SELECT knowledge_base_id FROM feishu_legacy_resources
 UNION SELECT knowledge_base_id FROM data_sources WHERE type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'
 ) s LEFT JOIN knowledge_bases k ON k.id=s.knowledge_base_id LEFT JOIN tenants t ON t.id=k.tenant_id
 WHERE s.knowledge_base_id IN (`
		const tail = `) AND (k.id IS NULL OR k.deleted_at IS NOT NULL OR t.id IS NULL OR t.status<>'active' OR t.deleted_at IS NOT NULL))`
		return query == head+inList(len(args))+tail
	case NativeWikiNamespaceD1ReleasedDenied:
		// Two `IN ?` halves flatten to 2*len(expected) scalar args; each half
		// must be the exact expected ID set.
		expected, ok := releasedExpectedKBs(tok)
		if !ok {
			return false
		}
		n := len(expected)
		if n == 0 || len(args) != 2*n {
			return false
		}
		if !releasedFlatExactIDSet(args[:n], expected) || !releasedFlatExactIDSet(args[n:], expected) {
			return false
		}
		const head = `SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id IN (`
		const mid = `) AND state IN ('hold','revoked')) OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id IN (`
		const tail = `) AND legacy_access_state IN ('hold','revoked'))`
		return query == head+inList(n)+mid+inList(n)+tail
	}
	return false
}

// CheckNativeEnabledReleasedReadSQL authenticates the fixed scalar guard
// bodies executed through a released read on the enabled fresh lease,
// including the bound identities against the released call's own id/kb and
// the executing context's original policy values. Only the original literal
// bodies with their exact original bound values are admitted; any other SQL or
// different bound value is refused before the driver (no generic Raw
// allowance).
func CheckNativeEnabledReleasedReadSQL(ctx context.Context, root *gorm.DB, tok *NativeEnabledReleasedToken, readKind NativeWikiNamespaceNSQL, callID, callKB string, query string, args []any) bool {
	if ctx == nil || root == nil || tok == nil || callKB == "" || len(callKB) > 256 || len(callID) > 256 {
		return false
	}
	stringArg := func(arg any) (string, bool) {
		s, ok := arg.(string)
		return s, ok
	}
	tenantArg := func(arg any) (uint64, bool) {
		switch v := arg.(type) {
		case uint64:
			return v, true
		case int64:
			if v < 0 {
				return 0, false
			}
			return uint64(v), true
		case int:
			if v < 0 {
				return 0, false
			}
			return uint64(v), true
		}
		return 0, false
	}
	placeholders := func(n int) string {
		if n <= 0 {
			return ""
		}
		out := make([]byte, 0, 2*n-1)
		for k := 0; k < n; k++ {
			if k > 0 {
				out = append(out, ',')
			}
			out = append(out, '?')
		}
		return string(out)
	}
	switch readKind {
	case NativeWikiNamespaceNEvaluationSQL:
		schema := evaluationSchema(root)
		if !schema.typed && !schema.history || len(args) != 3 {
			return false
		}
		kb, ok := stringArg(args[0])
		if !ok || kb != callKB {
			return false
		}
		allowed, ok := stringArg(args[1])
		if !ok {
			return false
		}
		tenant, ok := tenantArg(args[2])
		if !ok {
			return false
		}
		// Compare against the actual original evaluation access policy bound
		// in the executing context, never an invented restriction.
		wantTenant, wantKB := EvaluationCorpusAccess(ctx)
		if allowed != wantKB || tenant != wantTenant {
			return false
		}
		predicate := EvaluationCorpusSQL(root, "checked_kb.id", "?", "?")
		expected := "SELECT EXISTS(SELECT 1 FROM knowledge_bases checked_kb\n WHERE checked_kb.id=? AND NOT (" + predicate + "))"
		return query == expected
	case NativeWikiNamespaceNRevocationSQL:
		if len(args) != 1 {
			return false
		}
		id, ok := stringArg(args[0])
		if !ok || callID == "" || id != callID {
			return false
		}
		predicate, err := AssetSourceReadPredicate(root, "asset_source")
		if err != nil {
			return false
		}
		return query == "SELECT EXISTS(SELECT 1 FROM knowledges asset_source WHERE asset_source.id=? AND NOT ("+predicate.SQL+"))"
	case NativeWikiNamespaceNLocalSQL:
		if len(args) != 1 {
			return false
		}
		kb, ok := stringArg(args[0])
		if !ok || kb != callKB {
			return false
		}
		return query == "SELECT EXISTS(SELECT 1 FROM knowledge_bases k\nJOIN tenants t ON t.id=k.tenant_id WHERE k.id=? AND k.deleted_at IS NULL\nAND t.status='active' AND t.deleted_at IS NULL)"
	case NativeWikiNamespaceNClassificationSQL:
		const managedSQL = `EXISTS(SELECT 1 FROM feishu_legacy_resources WHERE knowledge_base_id=?)
OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND
(type IN ('feishu','feishu_drive','lark','lark_drive') OR legacy_access_state<>'unmanaged'))`
		if len(args) == 5 {
			id0, ok0 := stringArg(args[0])
			scope0, ok1 := stringArg(args[1])
			id2, ok2 := stringArg(args[2])
			kb3, ok3 := stringArg(args[3])
			kb4, ok4 := stringArg(args[4])
			if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || callID == "" || id0 != callID || scope0 != PersonalExactReceiptScope || id2 != callID || kb3 != callKB || kb4 != callKB {
				return false
			}
			expected := "SELECT\nEXISTS(SELECT 1 FROM knowledges WHERE id=? AND channel='feishu_personal') AS personal,\nEXISTS(SELECT 1 FROM task_pending_ops WHERE scope=? AND scope_id=?) AS exact_receipt,\n(" + managedSQL + ") AS managed"
			return query == expected
		}
		if len(args) == 2 {
			kb0, ok0 := stringArg(args[0])
			kb1, ok1 := stringArg(args[1])
			if !ok0 || !ok1 || kb0 != callKB || kb1 != callKB {
				return false
			}
			return query == "SELECT ("+managedSQL+") AS managed"
		}
		return false
	case NativeWikiNamespaceNDeniedSQL:
		if callID != "" {
			if len(args) != 4 {
				return false
			}
			kb0, ok0 := stringArg(args[0])
			id1, ok1 := stringArg(args[1])
			id2, ok2 := stringArg(args[2])
			kb3, ok3 := stringArg(args[3])
			if !ok0 || !ok1 || !ok2 || !ok3 || kb0 != callKB || id1 != callID || id2 != callID || kb3 != callKB {
				return false
			}
			const body = `SELECT
 EXISTS(SELECT 1 FROM feishu_legacy_resources
 WHERE knowledge_base_id=? AND knowledge_id=? AND state IN ('hold','revoked'))
 OR EXISTS(SELECT 1 FROM data_sources d JOIN knowledges k ON k.metadata->>'datasource_id'=d.id
 WHERE k.id=? AND d.knowledge_base_id=? AND d.deleted_at IS NULL AND d.legacy_access_state='revoked')`
			return query == body
		}
		// Whole-KB denied: kbID, WorkspaceWebReadTenant, kbID, then the
		// sourceStates IN ? values (flattened by GORM, one placeholder each).
		wantTenant := WorkspaceWebReadTenant(ctx)
		states := []string{"hold", "revoked"}
		if wantTenant != 0 {
			states = []string{"revoked"}
		}
		if len(args) != 3+len(states) {
			return false
		}
		kb0, ok0 := stringArg(args[0])
		boundTenant, ok1 := tenantArg(args[1])
		kb2, ok2 := stringArg(args[2])
		if !ok0 || !ok1 || !ok2 || kb0 != callKB || kb2 != callKB || boundTenant != wantTenant {
			return false
		}
		for k := range states {
			v, ok := stringArg(args[3+k])
			if !ok || v != states[k] {
				return false
			}
		}
		const head = "SELECT EXISTS(SELECT 1 FROM feishu_legacy_resources lr\nWHERE knowledge_base_id=? AND state IN ('hold','revoked')\n AND (?=0 OR EXISTS(SELECT 1 FROM knowledges existing_doc\n WHERE existing_doc.id=lr.knowledge_id AND existing_doc.deleted_at IS NULL)))\n OR EXISTS(SELECT 1 FROM data_sources WHERE knowledge_base_id=? AND legacy_access_state IN ("
		const tail = "))"
		return query == head+placeholders(len(states))+tail
	}
	return false
}
