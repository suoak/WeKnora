package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type NativeD1BasicLifetimeResultForTest struct {
	Queries, Rows, Raw                       uint64
	Encoded                                  uint64
	Affected                                 int
	DriverQueries, RegisteredRows            uint64
	Headers, ZeroFences, Materials, Profiles [25]uint64
	Lifetimes                                uint8
}

func nativeD1ResultForTest(d *nativeD1NamespaceParent) NativeD1BasicLifetimeResultForTest {
	return NativeD1BasicLifetimeResultForTest{Queries: d.queries, Rows: d.rows, Raw: d.raw, Encoded: d.encoded, Affected: len(d.affected), DriverQueries: d.actualDriverQueries, RegisteredRows: d.registeredRows, Headers: d.headerKinds, ZeroFences: d.zeroFenceKinds, Materials: d.materialKinds, Profiles: d.profileKinds, Lifetimes: d.lifetimes}
}

func NewNativeWikiD1ForTest(root *gorm.DB, ctx context.Context, kb string, ids []string) (*NativeWikiN1ForTest, error) {
	op, err := prepareNativeDefaultWebNamespaceD1(ctx, root, nativeDefaultNamespaceRequest{KB: kb, Sources: ids})
	if op == nil {
		return nil, err
	}
	return &NativeWikiN1ForTest{op: op}, err
}
func (h *NativeWikiN1ForTest) D1Result() NativeD1BasicLifetimeResultForTest {
	return nativeD1ResultForTest(h.op.d1)
}

// Rebuilds through the actual resolver and scope constructor; no grant or
// policy decision is synthesized for the selected/all-accessible controls.
func NativeD1WorkspaceModeForTest(ctx context.Context, requested *types.KnowledgeScope) (context.Context, error) {
	return NativeD1AuthenticatedWorkspaceForTest(ctx, ctx, requested)
}
func NativeD1AuthenticatedWorkspaceForTest(original, ctx context.Context, requested *types.KnowledgeScope) (context.Context, error) {
	s, strict, err := extractWebKnowledgeReadScope(original)
	if err != nil || !strict || s == nil {
		return nil, errors.Join(err, ErrForbidden)
	}
	w, err := s.workspaces.resolver.Resolve(ctx, requested)
	if err != nil {
		return nil, err
	}
	ctx, err = w.Context(ctx)
	if err != nil {
		return nil, err
	}
	kb, err := s.lookup.GetKnowledgeBaseByIDOnly(ctx, "public-kb")
	if err != nil {
		return nil, err
	}
	fresh, err := NewWebKnowledgeReadScope(ctx, w, []*types.KnowledgeBase{kb}, s.lookup, s.policy, s.documents)
	if err != nil {
		return nil, err
	}
	return fresh.Context(ctx)
}

// BASIC-LIFETIME ONLY. This deliberately does not check a KB/document or
// complete a namespace, and cannot be used as a namespace acceptance result.
func RunNativeD1BasicLifetimesForTest(root *gorm.DB, ctx context.Context, kb string) (result NativeD1BasicLifetimeResultForTest, err error) {
	return runNativeD1BasicLifetimesForTest(root, ctx, kb, false, false)
}
func RunNativeD1SwappedFreshScopeForTest(root *gorm.DB, ctx context.Context, kb string) (NativeD1BasicLifetimeResultForTest, error) {
	return runNativeD1BasicLifetimesForTest(root, ctx, kb, true, false)
}
func RunNativeD1KBLifetimesForTest(root *gorm.DB, ctx context.Context, kb string) (NativeD1BasicLifetimeResultForTest, error) {
	return runNativeD1BasicLifetimesForTest(root, ctx, kb, false, true)
}
func runNativeD1BasicLifetimesForTest(root *gorm.DB, ctx context.Context, kb string, swapped, kbReads bool) (result NativeD1BasicLifetimeResultForTest, err error) {
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict || scope == nil {
		return result, errors.Join(err, ErrForbidden)
	}
	parent, err := newNativeD1Parent(ctx, scope, nativeDefaultNamespaceRequest{KB: kb})
	if err != nil {
		return result, err
	}
	defer parent.cancel()
	defer func() {
		result = nativeD1ResultForTest(parent)
	}()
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
	if kbReads {
		row, e := parent.readers.kbs.GetKnowledgeBaseByIDOnly(parent.ctx, kb)
		if e != nil {
			return result, e
		}
		if row == nil || row.ID != kb || row.TenantID != op.originKBs[kb] {
			return result, ErrForbidden
		}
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
	if kbReads {
		row, e := parent.readers.kbs.GetKnowledgeBaseByIDOnly(parent.ctx, kb)
		if e != nil {
			return result, e
		}
		if row == nil || row.ID != kb || row.TenantID != op.originKBs[kb] {
			return result, ErrForbidden
		}
	}
	if err = op.owner.close(true, nil); err != nil {
		return result, err
	}
	if err = op.openD1Fresh(); err != nil {
		return result, err
	}
	freshContext := parent.ctx
	if swapped {
		freshContext = context.WithValue(freshContext, types.WebKnowledgeAccessContextKey, op.active)
	}
	if err = scope.workspaces.revalidateD1(freshContext, parent); err != nil {
		return result, err
	}
	if kbReads {
		row, e := parent.readers.kbs.GetKnowledgeBaseByIDOnly(parent.ctx, kb)
		if e != nil {
			return result, e
		}
		if row == nil || row.ID != kb || row.TenantID != op.originKBs[kb] {
			return result, ErrForbidden
		}
	}
	if err = op.closeD1Fresh(nil); err != nil {
		return result, err
	}
	result = nativeD1ResultForTest(parent)
	return result, nil
}
