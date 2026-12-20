package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Test binary only: exposes fixed admission attempts and scalar ownership
// observations. It cannot complete a namespace or issue source authority.
type NativeD1PrefixForTest struct {
	op                           *nativeDefaultNamespaceOperation
	testBoundUse, testCleanupUse *webScopeUse
	testForeignReservation       *webScopeReservation
	testForeignScope             *WebKnowledgeReadScope
}
type NativeD1AdmissionStateForTest struct {
	Busy, Tx, Current, Pending, Quarantined bool
	EndPending, EndAcknowledged             bool
	Queries                                 uint64
	NamespaceUses                           int
	OriginalUse                             bool
}

func NewNativeD1PrefixForTest(root *gorm.DB, ctx context.Context) (h *NativeD1PrefixForTest, err error) {
	return newNativeD1SourcesPrefixForTest(root, ctx, nil)
}
func NewNativeD1SourcesPrefixForTest(root *gorm.DB, ctx context.Context, ids []string) (*NativeD1PrefixForTest, error) {
	return newNativeD1SourcesPrefixForTest(root, ctx, ids)
}
func newNativeD1SourcesPrefixForTest(root *gorm.DB, ctx context.Context, ids []string) (h *NativeD1PrefixForTest, err error) {
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict || scope == nil {
		return nil, errors.Join(err, ErrForbidden)
	}
	d, err := newNativeD1Parent(ctx, scope, nativeDefaultNamespaceRequest{KB: "public-kb", Sources: ids})
	if err != nil {
		return nil, err
	}
	r, err := scope.tryReserveNativeScope()
	if err != nil {
		d.cancel()
		return nil, err
	}
	l, err := types.ReserveNativeDefaultLegacyObservations(ctx)
	if err != nil {
		d.cancel()
		return nil, errors.Join(err, r.release(scope))
	}
	resolver := scope.workspaces.resolver
	identity, err := WikiReadIdentity(ctx)
	if err != nil {
		return nil, err
	}
	op := &nativeDefaultNamespaceOperation{d1: d, original: ctx, root: root, request: nativeDefaultNamespaceRequest{KB: "public-kb", Sources: append([]string(nil), ids...)}, scope: scope, workspaces: scope.workspaces, resolver: resolver, reservation: r, legacy: l, completion: &nativeDefaultNamespaceCompletion{1}, services: [5]any{resolver.Users, resolver.Members, resolver.Tenants, scope.lookup, scope.documents}, grantIdentity: identity}
	d.op = op
	op.originWorkspace = captureNativeDefaultWorkspace(scope.workspaces)
	op.originScopePointer = scope.workspaces.scope
	op.originKBs = cloneNativeMap(scope.kbs)
	op.originSelections = cloneNativeSelections(scope.selections)
	r.parentCompletion = op.completion
	h = &NativeD1PrefixForTest{op: op}
	defer func() {
		if err != nil {
			err = errors.Join(err, op.abort(err))
		}
	}()
	d.inventory, err = types.CaptureNativeWikiKBGuardInventory(root)
	if err != nil {
		return h, err
	}
	d.fork, err = l.Fork(d.base)
	if err != nil {
		return h, err
	}
	err = op.openD1Prefix()
	return h, err
}
func (h *NativeD1PrefixForTest) Context() context.Context { return h.op.d1.ctx }

// Actual original capture/check/validation bodies, with their real services,
// hooks, guards and observations. Released-legacy and atomic final merge remain
// deliberately outside this partial body control and are not claimed complete.
func (h *NativeD1PrefixForTest) DocumentNamespaceBody() (NativeD1BasicLifetimeResultForTest, error) {
	op := h.op
	d := op.d1
	if err := op.validateOriginalScope(d.ctx); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.captureOriginalNamespace(d.ctx); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.closeD1Prefix(nil); err != nil {
		return nativeD1ResultForTest(d), err
	}
	d.phase = types.NativeWikiNamespaceD1PhaseFrame
	d.lifetimes++
	if err := op.openNamespaceFrame(d.fork, d.inventory); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.checkNamespace(); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.validateActiveFrame(); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.owner.close(true, nil); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.openD1Fresh(); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.validateOriginalScope(d.ctx); err != nil {
		return nativeD1ResultForTest(d), err
	}
	scratch := op.newOriginalScratchScope()
	op.active.observedMu.Lock()
	scratch.observed = cloneNativeMap(op.active.observed)
	op.active.observedMu.Unlock()
	scratch.nativeMaterials.expected = op.expectedMaterials
	if err := scratch.ValidateOutput(d.ctx); err != nil {
		return nativeD1ResultForTest(d), err
	}
	if err := op.closeD1Fresh(nil); err != nil {
		return nativeD1ResultForTest(d), err
	}
	return nativeD1ResultForTest(d), nil
}
func (h *NativeD1PrefixForTest) OriginalObservedCount() int {
	h.op.scope.observedMu.Lock()
	defer h.op.scope.observedMu.Unlock()
	return len(h.op.scope.observed)
}
func (h *NativeD1PrefixForTest) User(ctx context.Context, id string) (*types.User, error) {
	return h.op.users.GetUserByID(ctx, id)
}
func (h *NativeD1PrefixForTest) KB(id string) (*types.KnowledgeBase, error) {
	return h.op.kbs.GetKnowledgeBaseByIDOnly(h.Context(), id)
}
func (h *NativeD1PrefixForTest) Document(id string) (*types.Knowledge, error) {
	return h.op.documents.GetKnowledgeByIDOnly(h.Context(), id)
}
func (h *NativeD1PrefixForTest) Abort(e error) error { h.ClearInvalidUse(); return h.op.abort(e) }
func (h *NativeD1PrefixForTest) ValidateOriginal(ctx context.Context) error {
	return h.op.validateOriginalScope(ctx)
}
func (h *NativeD1PrefixForTest) CaptureForReleased() error {
	return h.op.captureOriginalNamespace(h.Context())
}
func (h *NativeD1PrefixForTest) CheckReleased() error { return h.op.checkD1ReleasedLegacy(h.Context()) }
func (h *NativeD1PrefixForTest) CorruptReleasedSequence() bool {
	s := h.op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil || s.current.n == nil || s.current.n.released == 0 || !s.current.admitting || s.current.queries != 0 {
		return false
	}
	// Negative control only: force the actual synchronous helper's first SQL
	// to disagree with its armed production grammar after the real BeginTx.
	s.current.n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNAssetSQL}
	return true
}
func (h *NativeD1PrefixForTest) InvalidateCoverage() { h.op.scope.RecordCoverageFailure() }
func (h *NativeD1PrefixForTest) OriginalDataUseActive() bool {
	h.op.scope.observedMu.Lock()
	defer h.op.scope.observedMu.Unlock()
	return h.op.reservation.ownerUse != nil || h.op.scope.nativeUses != 0
}
func (h *NativeD1PrefixForTest) InstallInvalidUse(mode string) error {
	op := h.op
	var use *webScopeUse
	var err error
	if mode == "wrong_reservation" {
		scratch := op.newOriginalScratchScope()
		r, e := scratch.tryReserveNativeScope()
		if e != nil {
			return e
		}
		other := &nativeDefaultNamespaceOperation{scope: scratch, reservation: r, completion: &nativeDefaultNamespaceCompletion{1}}
		r.parentCompletion = other.completion
		use, err = other.beginNativeReservationUse()
		if err != nil {
			return err
		}
		h.testForeignReservation = r
		h.testForeignScope = scratch
		h.testCleanupUse = use
	} else {
		use, err = op.beginNativeReservationUse()
		if err != nil {
			return err
		}
		if mode == "completed" {
			use.finish()
		} else {
			h.testCleanupUse = use
			copied := *use
			use = &copied
			if mode == "wrong_completion" {
				use.issued = use
				use.parentCompletion = &nativeDefaultNamespaceCompletion{1}
			}
		}
	}
	h.testBoundUse = use
	s := op.owner.state
	s.mu.Lock()
	op.d1.originalUse = use
	s.mu.Unlock()
	return nil
}
func (h *NativeD1PrefixForTest) ClearInvalidUse() {
	if h.testBoundUse == nil {
		return
	}
	s := h.op.owner.state
	s.mu.Lock()
	if h.op.d1.originalUse == h.testBoundUse {
		h.op.d1.originalUse = nil
	}
	s.mu.Unlock()
	if h.testCleanupUse != nil {
		h.testCleanupUse.finish()
	}
	if h.testForeignReservation != nil {
		_ = h.testForeignReservation.release(h.testForeignScope)
	}
	h.testBoundUse = nil
	h.testCleanupUse = nil
	h.testForeignReservation = nil
	h.testForeignScope = nil
}
func (h *NativeD1PrefixForTest) OwnerClose(commit bool, cause error) error {
	return h.op.owner.close(commit, cause)
}
func (h *NativeD1PrefixForTest) ReservationUse() error {
	use, err := h.op.beginNativeReservationUse()
	if err != nil {
		return err
	}
	use.finish()
	return nil
}
func (h *NativeD1PrefixForTest) Done() <-chan struct{} { return h.op.owner.state.done }
func (h *NativeD1PrefixForTest) Cancel()               { h.op.d1.cancel() }
func (h *NativeD1PrefixForTest) AttemptFrame() error {
	return h.op.openNamespaceFrame(h.op.d1.fork, h.op.d1.inventory)
}
func (h *NativeD1PrefixForTest) InvalidWebPending() {
	s := h.op.owner.state
	s.mu.Lock()
	h.op.webPending = &nativeDefaultWebRecord{}
	s.mu.Unlock()
}
func (h *NativeD1PrefixForTest) Snapshot() NativeD1AdmissionStateForTest {
	s := h.op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	r := NativeD1AdmissionStateForTest{Busy: s.rootBusy, Tx: s.tx != nil, Current: s.current != nil, Pending: s.pendingBegin, Quarantined: s.quarantined, Queries: s.d1.queries}
	r.NamespaceUses = s.namespaceUses
	r.OriginalUse = s.d1.originalUse != nil
	if s.current != nil {
		r.EndPending = s.current.endPending
		r.EndAcknowledged = s.current.endAcknowledged
	}
	return r
}

func (h *NativeD1PrefixForTest) CancelReservedBeforeDelivery() error {
	p := h.op.owner.frame.Statement.ConnPool.(*nativeA0Pool)
	c, err := p.nReserveFacade(h.Context(), NativeWikiNamespaceA0Users, h.op.workspaces.principal.ID)
	if err != nil {
		return err
	}
	c.cancel()
	return p.abortD1Admission(c, p.state.beginD1Call(c))
}
