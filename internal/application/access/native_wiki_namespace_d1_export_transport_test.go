package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type NativeD1BasicLifetimeResultForTest struct {
	Queries, Rows, Raw uint64
	Lifetimes          uint8
}

// BASIC-LIFETIME ONLY. This deliberately does not check a KB/document or
// complete a namespace, and cannot be used as a namespace acceptance result.
func RunNativeD1BasicLifetimesForTest(root *gorm.DB, ctx context.Context, kb string) (result NativeD1BasicLifetimeResultForTest, err error) {
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict || scope == nil {
		return result, errors.Join(err, ErrForbidden)
	}
	parent, err := newNativeD1Parent(ctx, scope, nativeDefaultNamespaceRequest{KB: kb})
	if err != nil {
		return result, err
	}
	defer parent.cancel()
	reservation, err := scope.tryReserveNativeScope()
	if err != nil {
		return result, err
	}
	legacy, err := types.ReserveNativeDefaultLegacyObservations(ctx)
	if err != nil {
		return result, errors.Join(err, reservation.release(scope))
	}
	r := scope.workspaces.resolver
	identity, err := WikiReadIdentity(ctx)
	if err != nil {
		return result, err
	}
	op := &nativeDefaultNamespaceOperation{d1: parent, original: ctx, root: root, request: nativeDefaultNamespaceRequest{KB: kb}, scope: scope, workspaces: scope.workspaces, resolver: r, reservation: reservation, legacy: legacy, completion: &nativeDefaultNamespaceCompletion{1}, services: [5]any{r.Users, r.Members, r.Tenants, scope.lookup, scope.documents}, grantIdentity: identity}
	parent.op = op
	op.originWorkspace = captureNativeDefaultWorkspace(scope.workspaces)
	op.originScopePointer = scope.workspaces.scope
	op.originKBs = cloneNativeMap(scope.kbs)
	op.originSelections = cloneNativeSelections(scope.selections)
	reservation.parentCompletion = op.completion
	defer func() { err = errors.Join(err, op.abort(err)) }()
	parent.inventory, err = types.CaptureNativeWikiKBGuardInventory(root)
	if err != nil {
		return result, err
	}
	parent.fork, err = legacy.Fork(parent.base)
	if err != nil {
		return result, err
	}
	if err = op.openD1Prefix(); err != nil {
		return result, err
	}
	if err = scope.workspaces.revalidateD1(parent.ctx, parent); err != nil {
		return result, err
	}
	if err = op.closeD1Prefix(nil); err != nil {
		return result, err
	}
	parent.phase = types.NativeWikiNamespaceD1PhaseFrame
	parent.lifetimes++
	if err = op.openNamespaceFrame(parent.fork, parent.inventory); err != nil {
		return result, err
	}
	if err = op.active.workspaces.revalidateD1(parent.ctx, parent); err != nil {
		return result, err
	}
	if err = op.owner.close(true, nil); err != nil {
		return result, err
	}
	if err = op.openD1Fresh(); err != nil {
		return result, err
	}
	if err = scope.workspaces.revalidateD1(parent.ctx, parent); err != nil {
		return result, err
	}
	if err = op.closeD1Fresh(nil); err != nil {
		return result, err
	}
	result = NativeD1BasicLifetimeResultForTest{parent.queries, parent.rows, parent.raw, parent.lifetimes}
	return result, nil
}
