package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Enabled released observation walk on the fresh lease.
//
// A2 contract: after frame release the second lease (the bounded fresh lease)
// runs the original CheckReleased walk on its own transaction before its
// identity/Authorize work. The walk uses the original guard bodies on a
// per-walk root view issued from the fresh frame; each guard-derived view is
// issued through the private types clone protocol with a one-use witness and
// admitted by the nominal NativeEnabledD1AdmitGuardView dispatch. Unsupported
// released kinds refuse before SQL and remain outside acceptance.

// runEnabledReleasedWalk performs the original released walk on the fresh
// lease frame. It never touches the original root handle.
func (op *nativeEnabledDocumentOperation) runEnabledReleasedWalk(legacy *types.NativeDefaultLegacyObservationBinding) error {
	if op == nil || op.owner == nil || op.owner.frame == nil || legacy == nil || op.legacy != legacy || op.origCtx == nil {
		return types.ErrLegacySourceRestricted
	}
	frame := op.owner.frame
	frameCtx := frame.Statement.Context
	if frameCtx == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if op.releasedActive {
		return types.ErrNativeWikiNamespaceD1
	}
	// Fixed sealed-plan protocol: non-allocating measurement bound to the
	// exact binding/original stamp/fork version/epoch/flags/shape -> parent
	// reservation -> drift re-verification of the same plan -> the builder
	// consumes that same plan and clones the original+fork union under the
	// owners' locks with no gap after validation. Reservations are cumulative
	// and never refunded.
	plan, err := legacy.MeasureD1CopyPlan()
	if err != nil {
		return err
	}
	if err := legacy.VerifyD1CopyPlan(plan); err != nil {
		return err
	}
	count, bytes := plan.Count(), plan.Bytes()
	if op.owner == nil || op.owner.state == nil || op.ledger == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	st := op.owner.state
	st.mu.Lock()
	if err := op.ledger.reserve(1024+64*count, count); err != nil {
		st.poison = st.poisonJoin(63, err)
		st.mu.Unlock()
		return err
	}
	if err := op.ledger.reserveEncoded(4*bytes + 256*count + 4096); err != nil {
		st.poison = st.poisonJoin(63, err)
		st.mu.Unlock()
		return err
	}
	st.mu.Unlock()
	// Re-verify the same sealed plan (complete stamp/version/flags/shape/size
	// equality); any drift, including equal-count/equal-length replacement,
	// refuses before the builder consumes it.
	if err := legacy.VerifyD1CopyPlan(plan); err != nil {
		return err
	}
	ctx, tok, err := types.BuildNativeEnabledReleasedContextWithPlan(frame, op.origCtx, legacy, plan)
	if err != nil {
		return err
	}
	if tok == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op.releasedActive, op.releasedTok = true, tok
	defer func() {
		op.releasedActive, op.releasedTok = false, nil
	}()
	err = types.CheckNativeEnabledReleased(frame, ctx, legacy)
	return err
}

// releasedTokenFor returns the sealed token when it is the exact one bound to
// this operation's active walk.
func (op *nativeEnabledDocumentOperation) releasedTokenFor(ctx context.Context) *types.NativeEnabledReleasedToken {
	if op == nil || !op.releasedActive || op.releasedTok == nil || ctx == nil {
		return nil
	}
	tok := types.NativeEnabledReleasedTokenOf(ctx)
	if tok == nil || tok != op.releasedTok || !tok.Binds(op.legacy) || tok.Frame() != op.owner.state.ctx {
		return nil
	}
	if !types.NativeEnabledReleasedTokenMatches(tok, op.legacy, tok.Frame()) {
		return nil
	}
	return tok
}

type releasedGuardExecution struct {
	parent     *gorm.DB
	kind       types.NativeWikiNamespaceD1Released
	slot       uint8
	generation uint64
	rootCausal bool
}

// startedEnabledReleased opens the enabled released call on the fresh lease.
// It is reached only from types.beginNativeD1Released for the enabled scratch
// marker; the ordinary non-enabled path is untouched. db must be an exact
// issued guard view admitted through the nominal witness dispatch for this
// exact kind.
func (p *nativeA0Pool) startedEnabledReleased(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, id, kb string) (bool, error) {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || db == nil || db.Statement == nil || db.Config == nil {
		return false, types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	ctx := db.Statement.Context
	tok := op.releasedTokenFor(ctx)
	if tok == nil || !tok.Binds(op.legacy) || tok.Frame() != p.state.ctx {
		return false, types.ErrNativeWikiNamespaceD1
	}
	if kind < types.NativeWikiNamespaceD1ReleasedOwner || kind > types.NativeWikiNamespaceD1ReleasedDenied {
		return false, fmt.Errorf("enabled released kind %d unsupported: %w", kind, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	parent, _, slot, rootCausal, admitted, generation, issued := tok.IssuedViewInfo(db)
	if !issued || !admitted || db.Statement.DB != db || generation != tok.ActiveGeneration() || !rootCausal {
		return false, types.ErrNativeWikiNamespaceD1
	}
	println("PROBE started kind", int(kind), "parentSlot", int(slot), "admitted", admitted)
	s := p.state
	s.mu.Lock()
	// A nested released request inside an active enabled released call (for
	// example PrivateKBOwner reached inside the Source walk) belongs to the
	// outer call's grammar. Its witness has already been validated and
	// consumed by the nominal admission for the active outer call.
	if c, _ := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call); c != nil {
		outer := s.current
		valid := outer == c && c.n != nil && c.n.enabledReleased != nil && c.n.enabledReleased.active &&
			c.n.enabledReleased.token == tok && types.NativeEnabledReleasedTokenOf(c.ctx) == tok &&
			c.n.enabledReleased.pendingNested != nil && c.n.enabledReleased.pendingNested.parent == parent &&
			c.n.enabledReleased.pendingNested.slot == slot && c.n.enabledReleased.pendingNested.kind == kind &&
			c.n.enabledReleased.pendingNested.generation == generation && parent != nil
		c.n.enabledReleased.pendingNested = nil
		if !valid {
			s.poison = s.poisonJoin(61, types.ErrNativeWikiNamespaceD1)
		}
		s.mu.Unlock()
		if !valid {
			return false, types.ErrNativeWikiNamespaceD1
		}
		return false, nil
	}
	if s.current != nil || s.phase != nativeA0Active || s.tx == nil || s.poison != nil || s.driverInFlight != 0 || s.rootBusy || s.pendingBegin || s.ctx.Err() != nil || ctx.Err() != nil || op.ledger == nil || op.ledger.currentOwner() != op.owner || tok.Frame() != s.ctx {
		s.mu.Unlock()
		return false, errors.Join(types.ErrNativeWikiNamespaceD1, s.poison)
	}
	if err := op.ledger.reserveEncoded(2048); err != nil {
		s.poison = s.poisonJoin(61, err)
		s.mu.Unlock()
		return false, err
	}
	tenant := op.walkTenant
	if tenant == 0 && op.persisted.Count == 1 {
		tenant = op.persisted.Tenant
	}
	n := &nativeDefaultNamespaceCall{released: kind, releasedConfig: db.Config, releasedDB: db, id: id, kb: kb, tenant: tenant, queryCap: 1, entered: true}
	switch kind {
	case types.NativeWikiNamespaceD1ReleasedOwner:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNOwnerSQL}
	case types.NativeWikiNamespaceD1ReleasedAssets:
		n.read = &nativeDefaultNamespaceRead{}
	case types.NativeWikiNamespaceD1ReleasedSource:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNAssetSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNRevocationSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNHandoffSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
		n.queryCap = 8
		if types.LocalSourceContentRead(ctx) {
			n.sequence = append(n.sequence[:4], types.NativeWikiNamespaceNLocalSQL)
			n.queryCap = 5
		}
		if id == "" {
			n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
			n.queryCap = 5
			if types.LocalSourceContentRead(ctx) {
				n.sequence = append(n.sequence[:2], types.NativeWikiNamespaceNLocalSQL)
				n.queryCap = 3
			}
		}
	case types.NativeWikiNamespaceD1ReleasedPrivate:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL}
		n.queryCap = 2
	case types.NativeWikiNamespaceD1ReleasedHandoff:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNHandoffSQL}
	case types.NativeWikiNamespaceD1ReleasedAlive, types.NativeWikiNamespaceD1ReleasedInvalid, types.NativeWikiNamespaceD1ReleasedDenied:
		n.read = &nativeDefaultNamespaceRead{}
	default:
		s.mu.Unlock()
		return false, fmt.Errorf("enabled released kind %d unsupported: %w", kind, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	child, cancel := context.WithCancel(ctx)
	c := &NativeWikiNamespaceA0Call{n: n, identity: s.identity, state: s, role: NativeWikiNamespaceA0Role(6), cancel: cancel}
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	rec := &nativeEnabledReleasedCall{active: true, token: tok, kind: kind, id: id, kb: kb, releasedConfig: db.Config, releasedDB: db, releasedStmt: db.Statement,
		view: db, parent: parent, config: db.Config, statement: db.Statement, ctx: ctx, slot: slot, generation: generation, rootCausal: rootCausal, topLevel: true}
	rec.views[0] = nativeEnabledReleasedView{db: db, cfg: db.Config, ctx: ctx}
	rec.viewCount = 1
	n.enabledReleased = rec
	s.current = c
	s.mu.Unlock()
	db.Statement.Context = c.ctx
	if !tok.RebindIssuedView(db) {
		_ = p.poisonReleasedIssue(c)
		return false, types.ErrNativeWikiNamespaceD1
	}
	return true, nil
}

// poisonReleasedIssue fences a released call whose issued view could not be
// rebound after context switching; it clears the partially started call.
func (p *nativeA0Pool) poisonReleasedIssue(c *NativeWikiNamespaceA0Call) error {
	s := p.state
	s.mu.Lock()
	if s.current == c {
		s.current = nil
	}
	s.poison = s.poisonJoin(61, types.ErrNativeWikiNamespaceD1)
	s.mu.Unlock()
	if c != nil {
		c.cancel()
	}
	return types.ErrNativeWikiNamespaceD1
}

// finishEnabledReleased settles the enabled released call on the fresh lease.
func (p *nativeA0Pool) finishEnabledReleased(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, cause error) error {
	if p == nil || p.state == nil || db == nil || db.Statement == nil {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	c, _ := db.Statement.Context.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if c == nil || c.state != p.state || c.n == nil || c.n.released != kind || c.n.releasedDB != db || c.n.releasedConfig != db.Config || c.n.enabledReleased == nil || c.n.enabledReleased.token == nil || !nativeA0IdentityValid(p.state, c.identity) {
		return errors.Join(cause, p.nPoison(types.ErrNativeWikiNamespaceD1))
	}
	if c.n.enabledReleased.topLevel {
		c.n.enabledReleased.token.FinishTopCall(db)
	}
	s := p.state
	s.mu.Lock()
	current := s.current == c && !c.finished && !c.finishing
	cause = errors.Join(cause, s.poison)
	s.mu.Unlock()
	if !current {
		return errors.Join(cause, p.nPoison(types.ErrNativeWikiNamespaceD1))
	}
	if cause == nil && c.n.read != nil {
		cause = errors.Join(cause, p.nConsume(db, 0, cause))
	}
	s.mu.Lock()
	if cause == nil {
		valid := true
		switch kind {
		case types.NativeWikiNamespaceD1ReleasedOwner:
			valid = c.n.hookChildren[types.NativeWikiNamespaceNOwnerBusiness] == 1
		case types.NativeWikiNamespaceD1ReleasedPrivate:
			valid = c.n.hookChildren[types.NativeWikiNamespaceNPrivateBusiness] == 1
		case types.NativeWikiNamespaceD1ReleasedSource:
			valid = c.n.hookChildren[types.NativeWikiNamespaceNAssetBusiness] == 1 && c.n.hookChildren[types.NativeWikiNamespaceNSourceBusiness] == 1
		case types.NativeWikiNamespaceD1ReleasedHandoff:
			valid = c.n.hookChildren[types.NativeWikiNamespaceNHandoffBusiness] == 1
		case types.NativeWikiNamespaceD1ReleasedAssets, types.NativeWikiNamespaceD1ReleasedAlive, types.NativeWikiNamespaceD1ReleasedInvalid, types.NativeWikiNamespaceD1ReleasedDenied:
			valid = true
		default:
			valid = false
		}
		if !valid {
			cause = types.ErrNativeWikiNamespaceD1
		}
	}
	c.n.exited, c.n.returned = true, true
	c.n.enabledReleased.active = false
	s.mu.Unlock()
	return c.Finish(cause)
}

// enabledReleasedGuardViewAdmitted reports whether db is the exact issued
// guard view bound to the live released call within the fixed 16-view bound.
func (p *nativeA0Pool) enabledReleasedGuardViewAdmitted(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if p == nil || c == nil || c.n == nil || c.n.enabledReleased == nil || db == nil || db.Statement == nil || db.Config == nil {
		return false
	}
	r := c.n.enabledReleased
	for i := uint8(0); i < r.viewCount; i++ {
		v := r.views[i]
		if v.db == db && v.cfg == db.Config && (v.ctx == db.Statement.Context || v.ctx == c.ctx) {
			return true
		}
	}
	// After the fixed call admission binds the issued view to the live call
	// context, admission is attested by the token's one-use admitted record.
	_, _, _, _, admitted, generation, issued := r.token.IssuedViewInfo(db)
	return issued && admitted && generation == r.token.ActiveGeneration() && generation == r.generation
}

// releasedGuardSlot maps each released guard kind to its single fixed causal
// clone-site slot. Values 4..11 correspond to the fixed guard clone bodies.
func releasedGuardSlot(kind types.NativeWikiNamespaceD1Released) uint8 {
	switch kind {
	case types.NativeWikiNamespaceD1ReleasedAssets:
		return 4
	case types.NativeWikiNamespaceD1ReleasedSource:
		return 5
	case types.NativeWikiNamespaceD1ReleasedAlive:
		return 6
	case types.NativeWikiNamespaceD1ReleasedInvalid:
		return 7
	case types.NativeWikiNamespaceD1ReleasedDenied:
		return 8
	case types.NativeWikiNamespaceD1ReleasedOwner:
		return 9
	case types.NativeWikiNamespaceD1ReleasedPrivate:
		return 10
	case types.NativeWikiNamespaceD1ReleasedHandoff:
		return 11
	}
	return 0
}

// NativeEnabledD1AdmitGuardView is the required nominal dispatch from the
// fixed types guard clone path. It validates the concrete private one-use
// witness against the exact live token/generation, fixed kind/slot grammar and
// this pool's exact writer/runtime state before recording the view once within
// the fixed 16-slot bound. Arbitrary or copied DBs carry no witness and are
// refused before any call is created.
func (p *nativeA0Pool) NativeEnabledD1AdmitGuardView(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, witness types.NativeEnabledReleasedGuardWitness) error {
	// The guard-derived view reaches admission from the fixed clone site with
	// the sealed walk context (token context), not yet the call context.
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	ctx := db.Statement.Context
	tok := op.releasedTokenFor(ctx)
	if tok == nil || !tok.Binds(op.legacy) || tok.Frame() != p.state.ctx {
		return types.ErrNativeWikiNamespaceD1
	}
	if kind < types.NativeWikiNamespaceD1ReleasedOwner || kind > types.NativeWikiNamespaceD1ReleasedDenied {
		return types.ErrNativeWikiNamespaceD1
	}
	if witness.Slot() == 0 || witness.Kind() != kind || !witness.Matches(db, tok, kind) || witness.Generation() != tok.ActiveGeneration() || witness.Parent() == nil || !witness.RootCausal() {
		return types.ErrNativeWikiNamespaceD1
	}
	dialect := p.provenance.dialect
	if db.Statement.DB != db || db.Config == p.provenance.frameConfig ||
		db.ConnPool != p || db.Config.ConnPool != p || db.Statement.ConnPool != p ||
		dialect == nil || p.provenance.root == nil || p.provenance.root.Config != p.provenance.rootConfig {
		return types.ErrNativeWikiNamespaceD1
	}
	// Closed witness-slot grammar: each released guard kind has exactly one
	// fixed causal clone-site slot, and its parent is a fixed traversal loop
	// view or another admitted call view.
	if witness.Slot() != releasedGuardSlot(kind) {
		return types.ErrNativeWikiNamespaceD1
	}
	if witness.ParentSlot() == 0 || witness.ParentSlot() == types.ReleasedSlotWalkRoot && witness.Slot() == 0 {
		return types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.poison != nil || s.phase != nativeA0Active {
		return types.ErrNativeWikiNamespaceD1
	}
	c := s.current
	if c == nil {
		// Top-level call: the issued guard view directly on the fixed walk
		// root (or a fixed traversal-loop view derived from it); slot denotes
		// the closed released kind.
		if s.tx == nil || s.rootBusy || s.driverInFlight != 0 || s.pendingBegin || s.ctx.Err() != nil || ctx.Err() != nil ||
			op.ledger == nil || op.ledger.currentOwner() != op.owner || tok.Frame() != s.ctx {
			return types.ErrNativeWikiNamespaceD1
		}
		if tok.WalkRoot() == nil {
			return types.ErrNativeWikiNamespaceD1
		}
		if !tok.AdmitTopLevelChild(db, kind) {
			return types.ErrNativeWikiNamespaceD1
		}
		return nil
	}
	// Nested released call inside the live top-level released call: closed
	// grammar Source -> {Private, Handoff} from the issued call view of the
	// outer call (or a traversal loop view derived from the walk root).
	r := c.n.enabledReleased
	if c.n == nil || r == nil || !r.active || r.token != tok || types.NativeEnabledReleasedTokenOf(c.ctx) != tok || c.ctx != ctx ||
		r.pendingNested != nil || r.viewCount >= uint8(len(r.views)) {
		return types.ErrNativeWikiNamespaceD1
	}
	// Closed nesting grammar: a nested released guard reached from the live
	// top-level call: Source nests Private/Handoff/Owner, Private nests
	// Owner. A nested body reached from an admitted walk-root-derived
	// traversal/loop view may re-enter Source (document loop) or Private/
	// Alive (metadata loop) or Handoff.
	parentPin, pslot, _, pcausal, padmitted, _, pissued := tok.IssuedViewInfo(witness.Parent())
	println("PROBE admit nested c.rkind", int(r.kind), "kind", int(kind), "parentSlot", int(pslot), "pissued", pissued, "padmitted", padmitted, "pcausal", pcausal)
	_ = parentPin
	fromLoop := pIssuedGuardLoop(tok, witness.Parent())
	println("PROBE fromLoop", fromLoop)
	allowed := fromLoop || (r.kind == types.NativeWikiNamespaceD1ReleasedSource &&
		(kind == types.NativeWikiNamespaceD1ReleasedPrivate || kind == types.NativeWikiNamespaceD1ReleasedHandoff || kind == types.NativeWikiNamespaceD1ReleasedOwner))
	if !allowed {
		println("PROBE allowed false c.rkind", int(r.kind), "kind", int(kind), "pslot", int(pslot))
		return types.ErrNativeWikiNamespaceD1
	}
	parentKind := r.kind
	if kind == types.NativeWikiNamespaceD1ReleasedOwner {
		parentKind = types.NativeWikiNamespaceD1ReleasedPrivate
	}
	if !tok.AdmitNestedChild(db, kind, parentKind) {
		println("PROBE nested admit fail2")
		return types.ErrNativeWikiNamespaceD1
	}
	if r.viewCount < uint8(len(r.views)) {
		r.views[r.viewCount] = nativeEnabledReleasedView{db: db, cfg: db.Config, ctx: db.Statement.Context}
		r.viewCount++
	}
	c.n.enabledReleased.pendingNested = &releasedGuardExecution{parent: witness.Parent(), kind: kind, slot: witness.Slot(), generation: witness.Generation(), rootCausal: witness.RootCausal()}
	return nil
}

// pIssuedGuardLoop reports whether db is a fixed traversal loop view issued
// directly from the walk root (document/metadata loop).
func pIssuedGuardLoop(tok *types.NativeEnabledReleasedToken, db *gorm.DB) bool {
	if tok == nil || db == nil {
		return false
	}
	parent, _, slot, _, admitted, _, ok := tok.IssuedViewInfo(db)
	if !ok || !admitted || parent == nil || parent != tok.WalkRoot() {
		return false
	}
	return slot == 2 || slot == 3
}

// NativeEnabledD1AdmitBodyView is the nominal admission for a released guard
// body view derived from an admitted call view (the handoff material query).
func (p *nativeA0Pool) NativeEnabledD1AdmitBodyView(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, witness types.NativeEnabledReleasedGuardWitness) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || db == nil || db.Statement == nil || db.Statement.Context == nil || db.Config == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	ctx := db.Statement.Context
	tok := op.releasedTokenFor(ctx)
	if tok == nil || !tok.Binds(op.legacy) || tok.Frame() != p.state.ctx || kind != types.NativeWikiNamespaceD1ReleasedHandoff {
		return types.ErrNativeWikiNamespaceD1
	}
	if witness.Slot() != 12 || witness.Kind() != kind || !witness.Matches(db, tok, kind) || witness.Generation() != tok.ActiveGeneration() || witness.Parent() == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if _, _, pSlot, _, pAdmitted, _, pIssued := tok.IssuedViewInfo(witness.Parent()); !pIssued || !pAdmitted || pSlot != releasedGuardSlot(types.NativeWikiNamespaceD1ReleasedHandoff) {
		return types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.poison != nil || s.phase != nativeA0Active {
		return types.ErrNativeWikiNamespaceD1
	}
	c := s.current
	if c == nil || c.n == nil || c.n.enabledReleased == nil || !c.n.enabledReleased.active ||
		(c.n.enabledReleased.kind != kind && c.n.enabledReleased.kind != types.NativeWikiNamespaceD1ReleasedSource) ||
		c.n.enabledReleased.token != tok || types.NativeEnabledReleasedTokenOf(c.ctx) != tok || c.ctx != ctx {
		return types.ErrNativeWikiNamespaceD1
	}
	if db.Statement.DB != db || db.ConnPool != p || db.Config.ConnPool != p || db.Statement.ConnPool != p || db.Config == p.provenance.frameConfig {
		return types.ErrNativeWikiNamespaceD1
	}
	r := c.n.enabledReleased
	if r.viewCount >= uint8(len(r.views)) {
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	if !tok.AdmitBodyView(db, kind) {
		return types.ErrNativeWikiNamespaceD1
	}
	r.views[r.viewCount] = nativeEnabledReleasedView{db: db, cfg: db.Config, ctx: db.Statement.Context}
	r.viewCount++
	return nil
}
