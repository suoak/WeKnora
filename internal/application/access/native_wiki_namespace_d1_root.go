package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func newNativeD1Parent(ctx context.Context, s *WebKnowledgeReadScope, r nativeDefaultNamespaceRequest) (*nativeD1NamespaceParent, error) {
	count, bytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	if err != nil {
		return nil, err
	}
	add := func(values ...string) bool {
		for _, v := range values {
			if len(v) > 256 {
				return false
			}
			bytes += uint64(len(v))
			if bytes > 1<<20 {
				return false
			}
		}
		return true
	}
	if !add(r.KB, s.workspaces.principal.ID) || len(r.Sources) > 4096 || len(s.kbs) > 4096 || len(s.selections) > 4096 || len(s.workspaces.tenantIDs) > 4096 {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	count += uint64(len(r.Sources) + len(s.kbs) + len(s.selections) + len(s.workspaces.tenantIDs))
	for _, id := range r.Sources {
		if !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	for id := range s.kbs {
		if !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	for id, selection := range s.selections {
		if len(selection.IDs) > 4096 || !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
		count += uint64(len(selection.IDs))
		for _, doc := range selection.IDs {
			if !add(doc) {
				return nil, &types.WikiMetadataReadBudgetError{}
			}
		}
	}
	count += uint64(len(s.workspaces.kbFilter))
	for _, id := range s.workspaces.kbFilter {
		if !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	s.observedMu.Lock()
	if len(s.observed) > 4096 {
		s.observedMu.Unlock()
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	count += uint64(len(s.observed))
	for id, b := range s.observed {
		if !add(id, b.kb) {
			s.observedMu.Unlock()
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	if count > 16384 {
		s.observedMu.Unlock()
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	d := &nativeD1NamespaceParent{affected: map[types.NativeWikiNamespaceD1Identity]struct{}{}}
	if err := d.reserveEncoded(4*bytes + 256*count + 4096); err != nil {
		s.observedMu.Unlock()
		return nil, err
	}
	if err := types.CheckNativeWikiNamespaceD1Affected(ctx, d.affected); err != nil {
		s.observedMu.Unlock()
		return nil, err
	}
	if err := d.addAffected(1, r.KB, 0); err != nil {
		s.observedMu.Unlock()
		return nil, err
	}
	if err := d.addAffected(3, s.workspaces.principal.ID, 0); err != nil {
		s.observedMu.Unlock()
		return nil, err
	}
	for kb := range s.kbs {
		if err := d.addAffected(1, kb, 0); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
	}
	for _, tenant := range s.workspaces.tenantIDs {
		if err := d.addAffected(4, "", tenant); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
	}
	if err := d.addAffected(4, "", s.workspaces.caller.TenantID); err != nil {
		s.observedMu.Unlock()
		return nil, err
	}
	for kb, selection := range s.selections {
		if err := d.addAffected(1, kb, 0); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
		for _, id := range selection.IDs {
			if err := d.addAffected(2, id, 0); err != nil {
				s.observedMu.Unlock()
				return nil, err
			}
		}
	}
	for _, id := range r.Sources {
		if err := d.addAffected(2, id, 0); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
	}
	for id, b := range s.observed {
		if err := d.addAffected(2, id, 0); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
		if err := d.addAffected(1, b.kb, 0); err != nil {
			s.observedMu.Unlock()
			return nil, err
		}
	}
	candidates := make(map[string]string, len(s.observed)+len(r.Sources))
	for id, b := range s.observed {
		candidates[id] = b.kb
	}
	s.observedMu.Unlock()
	for _, id := range r.Sources {
		if kb, exists := candidates[id]; exists && kb != r.KB {
			return nil, ErrForbidden
		}
		candidates[id] = r.KB
	}
	if len(candidates) > 4096 {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	limited, cancel := context.WithTimeout(ctx, 2*time.Second)
	d.base, d.cancel, d.candidates = limited, cancel, candidates
	return d, nil
}

func (op *nativeDefaultNamespaceOperation) openD1Prefix() error {
	d := op.d1
	if d == nil || d.lifetimes != 0 {
		return types.ErrNativeWikiNamespaceD1
	}
	if err := op.requireD1PriorRelease(); err != nil {
		return err
	}
	if err := d.beginOrdinaryLifetime(0, types.NativeWikiNamespaceD1PhasePrefix); err != nil {
		return err
	}
	return op.openNamespaceLifetime(d.fork, d.inventory, true)
}
func (op *nativeDefaultNamespaceOperation) closeD1Prefix(cause error) error {
	if op.d1 == nil || op.d1.phase != types.NativeWikiNamespaceD1PhasePrefix {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return op.owner.close(cause == nil, cause)
}
func (op *nativeDefaultNamespaceOperation) openD1Fresh() error {
	d := op.d1
	if d == nil || d.phase != types.NativeWikiNamespaceD1PhaseFrame || d.lifetimes != 2 || op.owner == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if err := op.requireD1PriorRelease(); err != nil {
		return err
	}
	if err := d.beginOrdinaryLifetime(2, types.NativeWikiNamespaceD1PhaseFresh); err != nil {
		return err
	}
	return op.openNamespaceLifetime(d.fork, d.inventory, true)
}

func (op *nativeDefaultNamespaceOperation) requireD1PriorRelease() error {
	if op == nil || op.d1 == nil || op.finished.Load() {
		return ErrNativeWikiNamespaceExpired
	}
	if err := op.d1.base.Err(); err != nil {
		return err
	}
	if op.owner == nil {
		return nil
	}
	s := op.owner.state
	select {
	case <-s.done:
	default:
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	s.mu.Lock()
	released := s.d1 == op.d1 && s.phase == nativeA0Closed && !s.quarantined && s.releaseErr == nil && s.current == nil && s.tx == nil && s.conn == nil && !s.rootBusy && !s.pendingBegin
	s.mu.Unlock()
	if !released {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	return nil
}
func (op *nativeDefaultNamespaceOperation) closeD1Fresh(cause error) error {
	if op.d1 == nil || op.d1.phase != types.NativeWikiNamespaceD1PhaseFresh {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return op.owner.close(cause == nil, cause)
}
func (op *nativeDefaultNamespaceOperation) checkD1ReleasedLegacy(ctx context.Context) error {
	if op.d1 == nil || op.owner == nil || !op.owner.state.rootRead || ctx != op.d1.ctx {
		return types.ErrNativeWikiNamespaceD1
	}
	if err := op.checkBinding(ctx); err != nil {
		return err
	}
	if err := op.chargeD1LegacyCopies(); err != nil {
		return err
	}
	return op.legacy.CheckReleased(op.owner.frame, op.original)
}

func (p *nativeA0Pool) poisonD1Root(cause error) error {
	if cause == nil || p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.d1 == nil || !nativeA0IdentityValid(p.state, p.provenance.identity) {
		return cause
	}
	s := p.state
	s.mu.Lock()
	if s.rootRead && s.d1 == p.provenance.n.d1 && s.phase == nativeA0Active {
		s.poison = s.poisonJoin(30, cause)
	}
	s.mu.Unlock()
	return cause
}

func (p *nativeA0Pool) NativeWikiNamespaceD1ReleasedBegin(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, id, kb string) (bool, error) {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.d1 == nil || db == nil || db.Statement == nil || db.Config == nil || db.ConnPool != p || db.Statement.ConnPool != p {
		return false, types.ErrNativeWikiNamespaceD1
	}
	// Enabled-only released observation walk on the fresh lease. This branch
	// is taken only when the sealed token is present in the context produced by
	// CheckNativeEnabledReleased; the ordinary non-enabled path below is
	// unchanged.
	if types.NativeEnabledReleasedTokenOf(db.Statement.Context) != nil {
		return p.startedEnabledReleased(db, kind, id, kb)
	}
	s, op := p.state, p.provenance.n.check
	ctx := db.Statement.Context
	if !s.rootRead || op.owner == nil || op.owner.state != s || op.d1.currentOwner() != op.owner || op.d1.phase == types.NativeWikiNamespaceD1PhaseFrame {
		return false, p.poisonD1Root(types.ErrNativeWikiNamespaceD1)
	}
	if c, _ := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call); c != nil {
		_, err := p.nCall(db)
		if err != nil || c.n.released == 0 {
			return false, errors.Join(err, p.poisonD1Root(types.ErrNativeWikiNamespaceD1))
		}
		return false, nil
	}
	if err := types.CheckNativeWikiNamespaceNEnrollment(db, op.d1.inventory); err != nil {
		return false, p.poisonD1Root(err)
	}
	if err := types.CheckNativeWikiNamespaceD1ReleasedTerminal(db, op.legacy, kind, id, kb); err != nil {
		return false, p.poisonD1Root(err)
	}
	if err := op.checkBinding(ctx); err != nil {
		return false, p.poisonD1Root(err)
	}
	if ctx.Value(nativeA0FrameKey{}) != s.identity {
		return false, p.poisonD1Root(ErrForbidden)
	}
	s.mu.Lock()
	charge := op.d1.reserveEncoded(2048)
	s.poison = s.poisonJoin(31, charge)
	s.mu.Unlock()
	if charge != nil {
		return false, charge
	}
	n := &nativeDefaultNamespaceCall{released: kind, releasedConfig: db.Config, releasedDB: db, id: id, kb: kb, tenant: op.originKBs[kb], queryCap: 1, entered: true}
	if kind == types.NativeWikiNamespaceD1ReleasedSource {
		n.docStamp = op.expectedMaterials[id]
	}
	switch kind {
	case types.NativeWikiNamespaceD1ReleasedOwner:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNOwnerSQL}
	case types.NativeWikiNamespaceD1ReleasedPrivate:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL}
		n.queryCap = 2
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
	case types.NativeWikiNamespaceD1ReleasedHandoff:
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNHandoffSQL}
	case types.NativeWikiNamespaceD1ReleasedAssets, types.NativeWikiNamespaceD1ReleasedAlive, types.NativeWikiNamespaceD1ReleasedInvalid, types.NativeWikiNamespaceD1ReleasedDenied:
		n.read = &nativeDefaultNamespaceRead{}
	default:
		return false, p.poisonD1Root(types.ErrNativeWikiNamespaceD1)
	}
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	c := &NativeWikiNamespaceA0Call{n: n, identity: s.identity, state: s, role: NativeWikiNamespaceA0Role(6), cancel: func() { cancel(); stop() }}
	c.ctx = context.WithValue(callCtx, nativeA0CallKey{}, c)
	s.mu.Lock()
	if s.phase != nativeA0Active || s.current != nil || s.driverInFlight != 0 || s.rootBusy || s.pendingBegin || s.tx != nil || s.poison != nil || ctx.Err() != nil || op.webPending != nil || s.namespaceUses != 0 {
		cause := errors.Join(types.ErrNativeWikiNamespaceD1, s.poison, ctx.Err())
		s.poison = s.poisonJoin(31, cause)
		s.mu.Unlock()
		c.cancel()
		return false, cause
	}
	s.current, s.rootBusy, c.admitting = c, true, true
	s.mu.Unlock()
	if err := s.beginD1Call(c); err != nil {
		return false, p.abortD1Admission(c, err)
	}
	s.mu.Lock()
	valid := s.current == c && s.phase == nativeA0Active && s.tx != nil && !s.pendingBegin && s.rootBusy && s.poison == nil && c.ctx.Err() == nil
	cause := errors.Join(s.poison, c.ctx.Err())
	if valid {
		c.admitting = false
	}
	s.mu.Unlock()
	if !valid {
		return false, p.abortD1Admission(c, errors.Join(cause, ErrNativeWikiNamespaceExpired))
	}
	db.Statement.Context = c.ctx
	return true, nil
}

func (p *nativeA0Pool) NativeWikiNamespaceD1ReleasedDone(db *gorm.DB, kind types.NativeWikiNamespaceD1Released, cause error) error {
	if db == nil || db.Statement == nil || db.ConnPool != p || db.Statement.ConnPool != p {
		return errors.Join(cause, p.nPoison(types.ErrNativeWikiNamespaceD1))
	}
	if types.NativeEnabledReleasedTokenOf(db.Statement.Context) != nil {
		return p.finishEnabledReleased(db, kind, cause)
	}
	c, _ := db.Statement.Context.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if c == nil || c.state != p.state || c.ctx != db.Statement.Context || c.n == nil || c.n.released != kind || c.n.releasedDB != db || c.n.releasedConfig != db.Config || db.Statement.Context.Value(nativeA0FrameKey{}) != p.state.identity || !nativeA0IdentityValid(p.state, c.identity) {
		return errors.Join(cause, p.nPoison(types.ErrNativeWikiNamespaceD1))
	}
	p.state.mu.Lock()
	current := p.state.current == c && !c.finished && !c.finishing
	cause = errors.Join(cause, p.state.poison)
	p.state.mu.Unlock()
	if !current {
		return errors.Join(cause, p.nPoison(types.ErrNativeWikiNamespaceD1))
	}
	if cause == nil && c.n.read != nil {
		cause = errors.Join(cause, p.nConsume(db, 0, cause))
	}
	s := p.state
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
		}
		if !valid {
			cause = types.ErrNativeWikiNamespaceD1
		}
	}
	c.n.exited, c.n.returned = true, true
	s.mu.Unlock()
	result := c.Finish(cause)
	if result != nil {
		return fmt.Errorf("D1 released terminal %d id=%q kb=%q: %w", kind, c.n.id, c.n.kb, result)
	}
	return nil
}

type nativeD1TxRequest struct {
	begin   bool
	call    *NativeWikiNamespaceA0Call
	result  chan error
	settled bool // state.mu; actual owner completion, before notification
	cause   error
}

func (s *nativeA0State) ownD1ShortTx(r *nativeD1TxRequest, shortLifetimeEnd *context.CancelFunc) (result error) {
	if shortLifetimeEnd == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if r != nil {
		defer func() { s.mu.Lock(); r.settled = true; r.cause = result; s.mu.Unlock(); s.signal() }()
	}
	s.mu.Lock()
	if !s.rootRead || s.conn == nil || s.driverInFlight != 0 || r == nil {
		s.poison = s.poisonJoin(32, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	c := r.call
	if r.begin {
		if c == nil || s.current != c || !c.admitting || c.finished || c.finishing || !s.rootBusy || s.tx != nil || s.phase != nativeA0Active || s.poison != nil || s.ctx.Err() != nil || c.ctx.Err() != nil {
			cause := errors.Join(types.ErrNativeWikiNamespaceD1, s.poison, s.ctx.Err())
			if c != nil {
				cause = errors.Join(cause, c.ctx.Err())
			}
			s.poison = s.poisonJoin(32, cause)
			s.mu.Unlock()
			return cause
		}
		if s.d1.txAttempts >= 131072 {
			s.poison = s.poisonJoin(32, &types.WikiMetadataReadBudgetError{})
			s.mu.Unlock()
			return &types.WikiMetadataReadBudgetError{}
		}
		s.d1.txAttempts++
		s.pendingBegin = true
		conn := s.conn
		s.mu.Unlock()
		s.signal()
		life, end := context.WithCancel(context.Background())
		tx, cause := conn.BeginTx(life, &sql.TxOptions{ReadOnly: true})
		s.mu.Lock()
		s.pendingBegin = false
		s.tx = tx
		*shortLifetimeEnd = end
		cause = errors.Join(cause, s.ctx.Err(), c.ctx.Err())
		if s.current != c || c.finished || c.finishing || s.phase != nativeA0Active || s.poison != nil {
			cause = errors.Join(cause, s.poison, ErrNativeWikiNamespaceExpired)
		}
		s.poison = s.poisonJoin(32, cause)
		s.mu.Unlock()
		s.signal()
		return cause
	}
	if c == nil || s.current != c || !c.finishing || !c.endPending || c.endAcknowledged || c.finished || s.pendingBegin || !s.rootBusy || c.n == nil || !c.n.returned && !c.admissionFailed {
		s.poison = s.poisonJoin(32, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	tx, end := s.tx, *shortLifetimeEnd
	commit := s.phase == nativeA0Active && s.poison == nil && s.ctx.Err() == nil && c.ctx.Err() == nil
	failedAdmission := c.admissionFailed && s.poison != nil
	s.mu.Unlock()
	var cause error
	if tx != nil {
		if commit {
			cause = tx.Commit()
		} else {
			cause = tx.Rollback()
		}
	} else if !failedAdmission {
		cause = types.ErrNativeWikiNamespaceD1
	}
	if end != nil {
		end()
	}
	s.mu.Lock()
	cause = errors.Join(cause, s.poison, s.ctx.Err(), c.ctx.Err())
	if s.phase != nativeA0Active {
		cause = errors.Join(cause, ErrNativeWikiNamespaceExpired)
	}
	s.tx = nil
	*shortLifetimeEnd = nil
	s.rootBusy = false
	c.endAcknowledged = true
	c.endPending = false
	c.endCause = cause
	s.poison = s.poisonJoin(32, cause)
	if c.endAbandoned {
		c.err = errors.Join(c.err, cause)
		c.finished = true
		c.finishing = false
		s.current = nil
	}
	s.mu.Unlock()
	s.signal()
	return cause
}

func (s *nativeA0State) readyD1Request(r *nativeD1TxRequest) (error, bool) {
	if r != nil {
		select {
		case cause := <-r.result:
			return cause, true
		default:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r != nil && r.settled {
		return r.cause, true
	}
	if r != nil && !r.begin && r.call != nil && r.call.endAcknowledged {
		return r.call.endCause, true
	}
	select {
	case <-s.done:
		return s.releaseErr, true
	default:
		return nil, false
	}
}

// Timeout ownership is decided under the same lock as owner acknowledgement.
// A late consumer cannot turn an already acknowledged result into quarantine.
func (s *nativeA0State) quarantineD1Request(r *nativeD1TxRequest, cause error) error {
	s.mu.Lock()
	if r != nil && r.settled {
		result := r.cause
		s.mu.Unlock()
		return result
	}
	if r != nil && !r.begin && r.call != nil && r.call.endAcknowledged {
		result := r.call.endCause
		s.mu.Unlock()
		return result
	}
	select {
	case <-s.done:
		result := s.releaseErr
		s.mu.Unlock()
		return errors.Join(cause, result, ErrNativeWikiNamespaceExpired)
	default:
	}
	cause = errors.Join(cause, s.ctx.Err(), ErrNativeWikiNamespaceReleaseUnconfirmed)
	if r != nil && r.call != nil {
		cause = errors.Join(cause, r.call.ctx.Err())
		if !r.begin {
			r.call.endAbandoned = true
		}
	}
	s.quarantined = true
	s.phase = nativeA0Quarantined
	s.poison = s.poisonJoin(33, cause)
	s.mu.Unlock()
	s.fence(false, cause)
	s.signal()
	return cause
}
func (s *nativeA0State) quarantineD1Handshake(cause error) error {
	return s.quarantineD1Request(nil, cause)
}

func (s *nativeA0State) waitD1Handshake(r *nativeD1TxRequest, expired <-chan time.Time) error {
	if cause, ready := s.readyD1Request(r); ready {
		return cause
	}
	select {
	case cause := <-r.result:
		return cause
	case <-s.done:
		if cause, ready := s.readyD1Request(r); ready {
			return cause
		}
		return ErrNativeWikiNamespaceExpired
	case <-expired:
		if cause, ready := s.readyD1Request(r); ready {
			return cause
		}
		return s.quarantineD1Request(r, nil)
	}
}

func (s *nativeA0State) beginD1Call(c *NativeWikiNamespaceA0Call) error {
	s.mu.Lock()
	valid := s.rootRead && c != nil && s.current == c && c.admitting && s.rootBusy && s.tx == nil && s.phase == nativeA0Active && s.poison == nil && c.ctx.Err() == nil
	cause := errors.Join(s.poison, s.ctx.Err())
	if c != nil {
		cause = errors.Join(cause, c.ctx.Err())
	}
	s.mu.Unlock()
	if !valid {
		return errors.Join(ErrNativeWikiNamespaceExpired, cause)
	}
	r := &nativeD1TxRequest{begin: true, call: c, result: make(chan error, 1)}
	timer := time.NewTimer(nativeA0CleanupGrace)
	defer timer.Stop()
	select {
	case s.d1Requests <- r:
		return s.waitD1Handshake(r, timer.C)
	case <-s.done:
		s.mu.Lock()
		cause := s.releaseErr
		s.mu.Unlock()
		return errors.Join(ErrNativeWikiNamespaceExpired, cause)
	case <-c.ctx.Done():
		return c.ctx.Err() // no unbuffered delivery occurred
	case <-timer.C:
		return s.quarantineD1Request(r, nil)
	}
}

// The single timer covers delivery AND acknowledgement, even when a commit
// close has not canceled ctx. The finishing call remains current throughout.
func (s *nativeA0State) endD1Call(c *NativeWikiNamespaceA0Call) error {
	r := &nativeD1TxRequest{call: c, result: make(chan error, 1)}
	s.mu.Lock()
	quarantined := s.quarantined
	cause := s.poison
	s.mu.Unlock()
	if quarantined {
		return s.quarantineD1Request(r, cause)
	}
	timer := time.NewTimer(nativeA0CleanupGrace)
	defer timer.Stop()
	if cause, ready := s.readyD1Request(r); ready {
		return cause
	}
	select {
	case s.d1Requests <- r:
		return s.waitD1Handshake(r, timer.C)
	case <-s.done:
		if cause, ready := s.readyD1Request(r); ready {
			return cause
		}
		return ErrNativeWikiNamespaceExpired
	case <-timer.C:
		if cause, ready := s.readyD1Request(r); ready {
			return cause
		}
		return s.quarantineD1Request(r, nil)
	}
}

// Two closed metadata recipes run once on each actually acquired resource.
// No query string, destination, callback or connection escapes this owner.
func (s *nativeA0State) checkD1Profile() error {
	query := func(second bool) (result error) {
		s.mu.Lock()
		if s.d1.queries >= s.d1.queryCeiling() {
			s.mu.Unlock()
			return &types.WikiMetadataReadBudgetError{}
		}
		s.d1.queries++
		if s.d1.registeredRows >= 131072 {
			s.mu.Unlock()
			return &types.WikiMetadataReadBudgetError{}
		}
		if err := s.d1.reserveEncoded(2048); err != nil {
			s.mu.Unlock()
			return err
		}
		if second {
			s.d1.profileKinds[types.NativeWikiNamespaceD1ProfileOctetLength]++
		} else {
			s.d1.profileKinds[types.NativeWikiNamespaceD1ProfileEncoding]++
		}
		if err := s.d1.reserve(2048, 2); err != nil {
			s.mu.Unlock()
			return err
		}
		tx, conn := s.tx, s.conn
		s.d1.actualDriverQueries++
		s.mu.Unlock()
		var rows *sql.Rows
		var err error
		if second {
			const statement = "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length'"
			if tx != nil {
				rows, err = tx.QueryContext(s.ctx, statement)
			} else {
				rows, err = conn.QueryContext(s.ctx, statement)
			}
		} else {
			if tx != nil {
				rows, err = tx.QueryContext(s.ctx, "PRAGMA encoding")
			} else {
				rows, err = conn.QueryContext(s.ctx, "PRAGMA encoding")
			}
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.d1.registeredRows++
		s.mu.Unlock()
		defer func() { result = errors.Join(result, rows.Close(), rows.Err()) }()
		if !rows.Next() {
			return errors.Join(types.ErrNativeWikiNamespaceD1, rows.Err())
		}
		if second {
			var name, typ, enc string
			var builtin, narg, flags int64
			if err = rows.Scan(&name, &builtin, &typ, &enc, &narg, &flags); err != nil {
				return err
			}
			if name != "octet_length" || builtin != 1 || typ != "s" || enc != "utf8" || narg != 1 || flags != 0x200800 {
				return types.ErrNativeWikiNamespaceD1
			}
		} else {
			var encoding string
			if err = rows.Scan(&encoding); err != nil {
				return err
			}
			if encoding != "UTF-8" {
				return types.ErrNativeWikiNamespaceD1
			}
		}
		if rows.Next() {
			return types.ErrNativeWikiNamespaceD1
		}
		return rows.Err()
	}
	if err := query(false); err != nil {
		return err
	}
	return query(true)
}

// Fixed collaborators are private to one operation and current owner. The
// original resolver and scope identities remain unchanged for binding checks.
type nativeD1NamespaceReaders struct {
	users     WebUserLookup
	members   WebMembershipLookup
	tenants   WebTenantLookup
	kbs       WebKnowledgeLookup
	documents WebDocumentLookup
}

func (d *nativeD1NamespaceParent) check(ctx context.Context) error {
	if d == nil || d.op == nil || d.op.finished.Load() {
		return types.ErrNativeWikiNamespaceD1
	}
	owner := d.currentOwner()
	if owner == nil || owner.state == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if ctx == nil {
		return ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s := owner.state
	s.mu.Lock()
	valid := s.phase == nativeA0Active && s.poison == nil && !s.quarantined && s.ctx.Err() == nil && s.d1 == d && ctx.Value(nativeA0FrameKey{}) == s.identity && ctx.Value(nativeA0CallKey{}) == nil
	cause := errors.Join(s.poison, s.ctx.Err())
	s.mu.Unlock()
	if !valid {
		return errors.Join(types.ErrNativeWikiNamespaceD1, cause)
	}
	return d.op.checkBinding(ctx)
}

func (a *WebWorkspaceAccess) revalidateD1(ctx context.Context, d *nativeD1NamespaceParent) error {
	if a == nil || a.resolver == nil {
		return ErrForbidden
	}
	if err := d.check(ctx); err != nil {
		return err
	}
	if err := a.MatchesContext(ctx); err != nil {
		return err
	}
	r := d.readers
	fresh, err := a.resolver.resolveWithReaders(ctx, a.scope, r.users, r.members, r.tenants)
	if err != nil {
		return err
	}
	if !sameWebWorkspaceAccess(a, fresh) {
		return ErrForbidden
	}
	return d.check(ctx)
}

func (s *WebKnowledgeReadScope) revalidateNamespace(ctx context.Context) error {
	if s == nil || s.workspaces == nil {
		return ErrForbidden
	}
	if s.d1 != nil {
		return s.workspaces.revalidateD1(ctx, s.d1)
	}
	return s.workspaces.Revalidate(ctx)
}

func (s *WebKnowledgeReadScope) readKBForNamespace(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if s.d1 == nil {
		return s.lookup.GetKnowledgeBaseByIDOnly(ctx, id)
	}
	if err := s.d1.check(ctx); err != nil {
		return nil, err
	}
	if s.d1.readers.kbs == nil {
		return nil, types.ErrNativeWikiNamespaceD1
	}
	return s.d1.readers.kbs.GetKnowledgeBaseByIDOnly(ctx, id)
}
func (s *WebKnowledgeReadScope) readDocumentForNamespace(ctx context.Context, id string) (*types.Knowledge, error) {
	if s.d1 == nil {
		return s.documents.GetKnowledgeByIDOnly(ctx, id)
	}
	if err := s.d1.check(ctx); err != nil {
		return nil, err
	}
	if s.d1.readers.documents == nil {
		return nil, types.ErrNativeWikiNamespaceD1
	}
	return s.d1.readers.documents.GetKnowledgeByIDOnly(ctx, id)
}
