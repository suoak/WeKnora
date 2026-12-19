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
// identity/Authorize work. The walk uses the original guard bodies; each
// guard read is admitted only through a released call authenticated by the
// sealed types token bound to this lease's own frame and legacy binding.
// Unsupported released kinds refuse before SQL and remain outside acceptance.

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
	// Two-pass fixed protocol: non-allocating measure of the original+fork
	// union footprint under the scratch owners' locks -> parent reservation ->
	// re-measure and refuse any drift BEFORE BuildNativeEnabledReleasedContext
	// clones the union. Reservations are cumulative and never refunded.
	count, bytes, err := legacy.D1CopyFootprint()
	if err != nil {
		return err
	}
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
	// Second non-allocating pass: same footprint and legacy stamp required.
	count2, bytes2, err := legacy.D1CopyFootprint()
	if err != nil {
		return err
	}
	if count2 != count || bytes2 != bytes {
		return ErrForbidden
	}
	ctx, tok, err := types.BuildNativeEnabledReleasedContext(frame, op.origCtx, legacy)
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
	return types.CheckNativeEnabledReleased(frame, ctx, legacy)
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
	tokBinds := types.NativeEnabledReleasedTokenMatches(tok, op.legacy, tok.Frame())
	if !tokBinds {
		return nil
	}
	return tok
}

// startedEnabledReleased opens the enabled released call on the fresh lease.
// It is reached only from types.beginNativeD1Released for the enabled scratch
// marker; the ordinary non-enabled path is untouched.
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
	s := p.state
	s.mu.Lock()
	// A nested released request inside an active enabled released call (for
	// example PrivateKBOwner reached inside the Source walk) belongs to the
	// outer call's grammar, exactly as the ordinary path treats a nested
	// released request through the active call.
	if c, _ := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call); c != nil {
		valid := s.current == c && c.n != nil && c.n.enabledReleased != nil && c.n.enabledReleased.active && c.n.enabledReleased.token == tok
		s.mu.Unlock()
		if !valid {
			return false, types.ErrNativeWikiNamespaceD1
		}
		return false, nil
	}
	if s.phase != nativeA0Active || s.tx == nil || s.current != nil || s.poison != nil || s.driverInFlight != 0 || s.rootBusy || s.pendingBegin || s.ctx.Err() != nil || ctx.Err() != nil || op.ledger == nil || op.ledger.currentOwner() != op.owner {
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
	n.enabledReleased = &nativeEnabledReleasedCall{active: true, token: tok, kind: kind, id: id, kb: kb, releasedConfig: db.Config, releasedDB: db, tokenCtx: ctx}
	// Admit the top-level guard view that reached the fixed types issuance
	// point for this call. It is the only view that may act as a terminal
	// frame for this call until other guards pass the same admission.
	if n.enabledReleased.viewCount >= uint8(len(n.enabledReleased.views)) {
		s.mu.Unlock()
		return false, ErrNativeWikiNamespaceUnsupportedTerminal
	}
	n.enabledReleased.views[n.enabledReleased.viewCount] = db
	n.enabledReleased.viewCount++
	s.current = c
	s.mu.Unlock()
	db.Statement.Context = c.ctx
	return true, nil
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

// enabledReleasedGuardViewAdmitted reports whether db is one of the guard
// views that a fixed types guard-issuance point (beginNativeD1Released) has
// already admitted on the live released call. Clones created outside that
// fixed issuance are never admitted.
func (p *nativeA0Pool) enabledReleasedGuardViewAdmitted(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if p == nil || c == nil || c.n == nil || c.n.enabledReleased == nil || db == nil || db.Statement == nil {
		return false
	}
	r := c.n.enabledReleased
	for i := uint8(0); i < r.viewCount; i++ {
		if r.views[i] == db {
			return true
		}
	}
	return false
}

// NativeEnabledD1AdmitGuardView is called by the fixed types guard-issuance
// point (beginNativeD1Released) with the guard's own derived view before that
// guard body can request any terminal. Only the exact live released call's
// token-bearing views are admitted, once each, within a fixed slot bound.
func (p *nativeA0Pool) NativeEnabledD1AdmitGuardView(db *gorm.DB) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || db == nil || db.Statement == nil || db.Statement.Context == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	ctx := db.Statement.Context
	tok := op.releasedTokenFor(ctx)
	if tok == nil || !tok.Binds(op.legacy) || tok.Frame() != p.state.ctx {
		return types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil {
		// Top-level call: admission happens when ReleasedBegin creates the
		// call for this exact guard db.
		return nil
	}
	if s.phase != nativeA0Active || c.n == nil || c.n.enabledReleased == nil || !c.n.enabledReleased.active ||
		types.NativeEnabledReleasedTokenOf(c.ctx) != c.n.enabledReleased.token {
		return types.ErrNativeWikiNamespaceD1
	}
	r := c.n.enabledReleased
	for i := uint8(0); i < r.viewCount; i++ {
		if r.views[i] == db {
			return types.ErrNativeWikiNamespaceD1
		}
	}
	if db.Statement.DB != db || db.Statement.ConnPool != p || db.ConnPool != p || db.Config == nil || db.Config.ConnPool != p ||
		db.Config == p.provenance.frameConfig ||
		(db.Statement.Context != c.ctx && db.Statement.Context != r.tokenCtx) ||
		db.Plugins[nativeEnabledLegacyGuardPlugin] == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if r.viewCount >= uint8(len(r.views)) {
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	r.views[r.viewCount] = db
	r.viewCount++
	return nil
}
