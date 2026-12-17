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
	op *nativeDefaultNamespaceOperation
}
type NativeD1AdmissionStateForTest struct {
	Busy, Tx, Current, Pending, Quarantined bool
	EndPending, EndAcknowledged             bool
	Queries                                 uint64
}

func NewNativeD1PrefixForTest(root *gorm.DB, ctx context.Context) (h *NativeD1PrefixForTest, err error) {
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict || scope == nil {
		return nil, errors.Join(err, ErrForbidden)
	}
	d, err := newNativeD1Parent(ctx, scope, nativeDefaultNamespaceRequest{KB: "public-kb"})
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
	op := &nativeDefaultNamespaceOperation{d1: d, original: ctx, root: root, request: nativeDefaultNamespaceRequest{KB: "public-kb"}, scope: scope, workspaces: scope.workspaces, resolver: resolver, reservation: r, legacy: l, completion: &nativeDefaultNamespaceCompletion{1}, services: [5]any{resolver.Users, resolver.Members, resolver.Tenants, scope.lookup, scope.documents}, grantIdentity: identity}
	d.op = op
	op.originWorkspace = captureNativeDefaultWorkspace(scope.workspaces)
	op.originScopePointer = scope.workspaces.scope
	op.originKBs = cloneNativeMap(scope.kbs)
	op.originSelections = cloneNativeSelections(scope.selections)
	r.parentCompletion = op.completion
	h = &NativeD1PrefixForTest{op}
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
func (h *NativeD1PrefixForTest) User(ctx context.Context, id string) (*types.User, error) {
	return h.op.users.GetUserByID(ctx, id)
}
func (h *NativeD1PrefixForTest) KB(id string) (*types.KnowledgeBase, error) {
	return h.op.kbs.GetKnowledgeBaseByIDOnly(h.Context(), id)
}
func (h *NativeD1PrefixForTest) Document(id string) (*types.Knowledge, error) {
	return h.op.documents.GetKnowledgeByIDOnly(h.Context(), id)
}
func (h *NativeD1PrefixForTest) Abort(e error) error { return h.op.abort(e) }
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
