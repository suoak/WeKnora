package access

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"unsafe"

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

// Immutable diagnostic scalars only. Call after the synchronous namespace
// method returns, with no concurrent next operation/frame transition. Resource
// cleanup may still be active; its actual state mutex protects this copy.
type NativeD1EngineSnapshotForTest struct {
	Available                                    bool
	Busy, PendingBegin, Current, Tx, Quarantined bool
	DriverInFlight                               int
	Phase, Lifetimes                             uint8
	Queries, DriverQueries, RegisteredRows       uint64
	Headers, Materials, Profiles                 [25]uint64
	TerminalKind                                 uint8
	HeaderOpen, Attempted, Material, Done        bool
}

func (h *NativeWikiN1ForTest) D1EngineSnapshotForTest() (r NativeD1EngineSnapshotForTest) {
	if h == nil || h.op == nil || h.op.d1 == nil || h.op.owner == nil || h.op.owner.state == nil {
		return r
	}
	s := h.op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.d1 != h.op.d1 {
		return r
	}
	d := s.d1
	r.Available = true
	r.Busy, r.PendingBegin, r.Current, r.Tx, r.Quarantined = s.rootBusy, s.pendingBegin, s.current != nil, s.tx != nil, s.quarantined
	r.DriverInFlight = s.driverInFlight
	r.Phase, r.Lifetimes = uint8(d.phase), d.lifetimes
	r.Queries, r.DriverQueries, r.RegisteredRows = d.queries, d.actualDriverQueries, d.registeredRows
	r.Headers, r.Materials, r.Profiles = d.headerKinds, d.materialKinds, d.profileKinds
	if s.current != nil && s.current.n != nil && len(s.current.n.d1) != 0 {
		t := s.current.n.d1[len(s.current.n.d1)-1]
		r.TerminalKind = uint8(t.kind)
		r.HeaderOpen, r.Attempted, r.Material, r.Done = t.headerOpen, t.attempted, t.material, t.done
	}
	return r
}

// Test synchronization only: authenticate the actual private data-owner object
// and use its real mutex. No lock/fact copy or production capability is added.
func (h *NativeWikiN1ForTest) d1ActualLegacyForTest(fork bool) (reflect.Value, *sync.Mutex, error) {
	if h == nil || h.op == nil || h.op.d1 == nil || h.op.legacy == nil {
		return reflect.Value{}, nil, ErrForbidden
	}
	ctx, slot := h.op.original, "original"
	if fork {
		ctx, slot = h.op.d1.fork, "fork"
	}
	if ctx == nil {
		return reflect.Value{}, nil, ErrForbidden
	}
	value := reflect.ValueOf(ctx.Value(types.ContextKey("feishu_legacy_read_scope")))
	if !value.IsValid() || value.Kind() != reflect.Pointer || value.IsNil() || value.Type().Elem().Name() != "legacyReadScope" || value.Type().Elem().PkgPath() != "github.com/Tencent/WeKnora/internal/types" {
		return reflect.Value{}, nil, ErrForbidden
	}
	bound := reflect.ValueOf(h.op.legacy).Elem().FieldByName(slot)
	if !bound.IsValid() || bound.Kind() != reflect.Pointer || bound.IsNil() || bound.Pointer() != value.Pointer() {
		return reflect.Value{}, nil, ErrForbidden
	}
	field := value.Elem().FieldByName("mu")
	if !field.IsValid() || field.Type() != reflect.TypeOf(sync.Mutex{}) || !field.CanAddr() || field.UnsafeAddr() == 0 {
		return reflect.Value{}, nil, ErrForbidden
	}
	mutex := (*sync.Mutex)(unsafe.Pointer(field.UnsafeAddr()))
	return value.Elem(), mutex, nil
}

func (h *NativeWikiN1ForTest) LockD1ActualForkForTest() (func(), error) {
	_, mutex, err := h.d1ActualLegacyForTest(true)
	if err != nil {
		return nil, err
	}
	mutex.Lock()
	var once sync.Once
	return func() { once.Do(mutex.Unlock) }, nil
}

type NativeD1LegacyObservationsForTest struct {
	Version, Epoch     uint64
	Counts             [7]int
	Conflict, Excluded bool
}

func (h *NativeWikiN1ForTest) D1OriginalLegacyForTest() (NativeD1LegacyObservationsForTest, error) {
	value, mutex, err := h.d1ActualLegacyForTest(false)
	if err != nil {
		return NativeD1LegacyObservationsForTest{}, err
	}
	mutex.Lock()
	defer mutex.Unlock()
	result := NativeD1LegacyObservationsForTest{Version: value.FieldByName("nativeVersion").Uint(), Epoch: value.FieldByName("nativeEpoch").Uint(), Conflict: value.FieldByName("assetConflict").Bool(), Excluded: value.FieldByName("excluded").Bool()}
	for i, name := range []string{"nativeBindings", "kb", "metadata", "documents", "handoffs", "assetVersions", "wikiMetadata"} {
		result.Counts[i] = value.FieldByName(name).Len()
	}
	return result, nil
}
func (h *NativeWikiN1ForTest) CancelD1ParentForTest()      { h.op.d1.cancel() }
func (h *NativeWikiN1ForTest) D1ParentErrorForTest() error { return h.op.d1.base.Err() }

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
