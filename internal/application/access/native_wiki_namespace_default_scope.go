package access

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/Tencent/WeKnora/internal/types"
)

func cloneNativeMap[K comparable, V any](source map[K]V) map[K]V { return maps.Clone(source) }
func cloneNativeSelections(source map[string]WebDocumentSelection) map[string]WebDocumentSelection {
	out := make(map[string]WebDocumentSelection, len(source))
	for key, value := range source {
		out[key] = WebDocumentSelection{value.Mode, slices.Clone(value.IDs)}
	}
	return out
}

func (op *nativeDefaultNamespaceOperation) beginNativeReservationUse() (*webScopeUse, error) {
	if op == nil || op.completion == nil || op.scope == nil {
		return nil, ErrForbidden
	}
	if op.finished.Load() {
		return nil, ErrForbidden
	}
	if op.owner != nil {
		select {
		case <-op.owner.state.done:
		default:
			if op.d1 == nil || !op.owner.state.rootRead {
				return nil, ErrNativeWikiNamespaceExpired
			}
		}
		state := op.owner.state
		state.mu.Lock()
		released := (state.phase == nativeA0Closed || op.d1 != nil && state.rootRead && state.phase == nativeA0Active) && !state.quarantined && state.releaseErr == nil && state.current == nil && state.driverInFlight == 0 && state.namespaceUses == 0 && !state.rootBusy && !state.pendingBegin
		var cause error
		if op.d1 != nil {
			cause = errors.Join(state.poison, state.releaseErr)
			if state.ctx == nil {
				released = false
				cause = errors.Join(cause, ErrNativeWikiNamespaceExpired)
			} else {
				cause = errors.Join(cause, state.ctx.Err())
			}
		}
		state.mu.Unlock()
		if !released {
			if op.d1 != nil {
				return nil, errors.Join(ErrNativeWikiNamespaceExpired, cause)
			}
			return nil, ErrNativeWikiNamespaceExpired
		}
	}
	s := op.scope
	r := op.reservation
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if r == nil || r.scope != s || !r.active || s.nativeReservation != r || s.nativeUses != 0 || r.ownerUse != nil || r.parentCompletion != op.completion || r.stamp != s.accountingStampLocked() {
		return nil, ErrForbidden
	}
	use := &webScopeUse{scope: s, active: true, ownerReservation: r, parentCompletion: op.completion}
	use.issued = use
	r.ownerUse = use
	return use, nil
}

func (op *nativeDefaultNamespaceOperation) constructActiveScope(ctx context.Context) context.Context {
	source := op.workspaces
	resolver := &WebWorkspaceAccessResolver{Users: op.users, Members: op.members, Tenants: op.tenants}
	workspace := &WebWorkspaceAccess{resolver: resolver, scope: source.scope.Clone(), legacy: source.legacy, mode: source.mode, principal: source.principal, caller: source.caller, tenantIDs: slices.Clone(source.tenantIDs), grants: maps.Clone(source.grants), grantList: slices.Clone(source.grantList), kbFilter: slices.Clone(source.kbFilter), kbFilterSet: maps.Clone(source.kbFilterSet)}
	observed := maps.Clone(op.expectedDocs)
	version := op.initialWebVersion
	epoch := op.reservation.stamp.epoch
	incomplete := op.reservation.stamp.incomplete
	active := &WebKnowledgeReadScope{workspaces: workspace, kbs: maps.Clone(op.originKBs), lookup: op.kbs, documents: op.documents, selections: cloneNativeSelections(op.originSelections), observed: observed, observationVersion: version, coverageEpoch: epoch, coverageIncomplete: incomplete, graphSlots: make(chan struct{}, 4)}
	active.nativeDefault = op
	active.d1 = op.d1
	active.nativeMaterials = &nativeDefaultMaterialRecords{expected: maps.Clone(op.expectedMaterials), observed: map[string]string{}}
	op.active = active
	op.activeWorkspace = workspace
	op.activeResolver = resolver
	return context.WithValue(context.WithValue(ctx, types.WebWorkspaceAccessContextKey, workspace), types.WebKnowledgeAccessContextKey, active)
}

func (op *nativeDefaultNamespaceOperation) completeNamespace() (err error) {
	if op == nil || op.finished.Load() || op.owner == nil {
		return ErrForbidden
	}
	if !op.completing.CompareAndSwap(false, true) {
		op.poisonFrame(ErrNativeWikiNamespaceBusy)
		return ErrNativeWikiNamespaceBusy
	}
	defer op.completing.Store(false)

	defer func() {
		value := recover()
		if value != nil {
			err = errors.Join(err, ErrNativeWikiNamespacePanic)
		}
		if err != nil || value != nil {
			err = errors.Join(err, op.abort(err))
		}
		if value != nil {
			panic(value)
		}
	}()
	if !op.namespaceChecked.Load() {
		return ErrForbidden
	}
	err = op.validateActiveFrame()
	if err != nil {
		return err
	}
	if err = op.owner.close(true, nil); err != nil {
		return err
	}
	// No original-root accessor is called before the dedicated Conn is released.
	if err = op.checkBinding(op.original); err != nil {
		return err
	}
	rootScratchContext := types.WithLegacyReadScope(op.original)
	if op.d1 != nil {
		if err = op.openD1Fresh(); err != nil {
			return err
		}
		rootScratchContext = op.d1.ctx
	}
	if err = op.validateOriginalScope(rootScratchContext); err != nil {
		return err
	}
	op.active.observedMu.Lock()
	if op.d1 != nil {
		state := op.owner.state
		state.mu.Lock()
		charge := op.d1.reserveEncoded(uint64(len(op.active.observed)) * 512)
		state.mu.Unlock()
		if charge != nil {
			op.active.observedMu.Unlock()
			return charge
		}
	}
	union := maps.Clone(op.active.observed)
	incomplete := op.active.coverageIncomplete
	op.active.observedMu.Unlock()
	if incomplete {
		return ErrWebKnowledgeCoverageIncomplete
	}
	op.scope.observedMu.Lock()
	for id, binding := range op.scope.observed {
		if current, ok := union[id]; ok && current != binding {
			op.scope.observedMu.Unlock()
			return ErrForbidden
		}
		union[id] = binding
	}
	op.scope.observedMu.Unlock()
	// Explicit field construction: scratch shares only immutable native original
	// collaborators and owns all maps/mutex/channel; no service/scope lock copies.
	if err = op.chargeD1ScopeCopies(); err != nil {
		return err
	}
	scratch := &WebKnowledgeReadScope{nativeMaterials: &nativeDefaultMaterialRecords{expected: maps.Clone(op.expectedMaterials), observed: map[string]string{}}, workspaces: op.workspaces, kbs: maps.Clone(op.originKBs), lookup: op.scope.lookup, policy: nil, documents: op.scope.documents, selections: cloneNativeSelections(op.originSelections), observed: maps.Clone(union), graphSlots: make(chan struct{}, 4)}
	scratch.d1 = op.d1
	if err = scratch.ValidateOutput(rootScratchContext); err != nil {
		return err
	}
	if op.d1 != nil {
		err = op.checkD1ReleasedLegacy(rootScratchContext)
	} else {
		err = op.legacy.CheckReleased(op.root, op.original)
	}
	if err != nil {
		return err
	}
	if op.d1 != nil {
		if err = op.closeD1Fresh(nil); err != nil {
			return err
		}
	}
	if err = op.checkBinding(op.original); err != nil {
		return err
	}
	if err = op.owner.provenance.n.inventory.Check(op.root, true); err != nil {
		return err
	}
	if op.d1 != nil {
		if err = op.d1.base.Err(); err != nil {
			return err
		}
	}
	if err = op.chargeD1LegacyCopies(); err != nil {
		return err
	}
	prepared, err := types.PrepareNativeNamespaceLegacyUnion(op.legacy)
	if err != nil {
		return err
	}
	s := op.scope
	r := op.reservation
	s.observedMu.Lock()
	if !r.active || s.nativeReservation != r || r.ownerUse != nil || s.nativeUses != 0 || r.parentCompletion != op.completion || r.stamp != s.accountingStampLocked() {
		s.coverageFailureLocked()
		s.observedMu.Unlock()
		return ErrForbidden
	}
	next := s.observationVersion
	for id := range union {
		if _, exists := s.observed[id]; !exists {
			if next == ^uint64(0) {
				s.observedMu.Unlock()
				return ErrForbidden
			}
			next++
		}
	}
	if err = types.PrepareNativeNamespaceLegacyMerge(prepared); err != nil {
		s.observedMu.Unlock()
		return err
	}
	// D1 merge admission linearizes here, after every blocking preparation
	// and both data-owner locks, before either observation assignment.
	if op.d1 != nil {
		if err = op.d1.base.Err(); err != nil {
			prepared.AbortPrepared()
			s.observedMu.Unlock()
			return err
		}
	}
	// No-fail preallocated assignment segment. Both validations precede writes.
	prepared.ApplyPrepared()
	s.observed = union
	s.observationVersion = next
	r.active = false
	s.nativeReservation = nil
	prepared.FinishPrepared()
	s.observedMu.Unlock()
	op.finished.Store(true)
	if op.d1 != nil {
		op.d1.cancel()
	}
	return nil
}

type nativeDefaultWorkspaceIdentity struct {
	scope     *types.KnowledgeScope
	legacy    bool
	mode      types.KnowledgeScopeMode
	principal types.Principal
	caller    types.Caller
	tenants   []uint64
	grants    map[uint64]WebWorkspaceGrant
	grantList []WebWorkspaceGrant
	filter    []string
	filterSet map[string]struct{}
}

func captureNativeDefaultWorkspace(a *WebWorkspaceAccess) nativeDefaultWorkspaceIdentity {
	if a == nil {
		return nativeDefaultWorkspaceIdentity{}
	}
	return nativeDefaultWorkspaceIdentity{a.scope.Clone(), a.legacy, a.mode, a.principal, a.caller, slices.Clone(a.tenantIDs), maps.Clone(a.grants), slices.Clone(a.grantList), slices.Clone(a.kbFilter), maps.Clone(a.kbFilterSet)}
}

func nativeDefaultExactFacade(value any, role NativeWikiNamespaceA0Role) bool {
	names := [5]string{"nativeNUsers", "nativeNMembers", "nativeNTenants", "nativeNKBs", "nativeNDocuments"}
	if role < NativeWikiNamespaceA0Users || role > NativeWikiNamespaceDocuments {
		return false
	}
	t := reflect.TypeOf(value)
	return t != nil && t.Kind() == reflect.Pointer && !reflect.ValueOf(value).IsNil() && t.Elem().PkgPath() == "github.com/Tencent/WeKnora/internal/application/service" && t.Elem().Name() == names[int(role)-1]
}

func (op *nativeDefaultNamespaceOperation) newOriginalScratchScope() *WebKnowledgeReadScope {
	op.scope.observedMu.Lock()
	observed := maps.Clone(op.scope.observed)
	version := op.scope.observationVersion
	op.scope.observedMu.Unlock()
	return &WebKnowledgeReadScope{d1: op.d1, nativeMaterials: &nativeDefaultMaterialRecords{observed: map[string]string{}}, workspaces: op.workspaces, kbs: maps.Clone(op.originKBs), lookup: op.scope.lookup, documents: op.scope.documents, selections: cloneNativeSelections(op.originSelections), observed: observed, observationVersion: version, graphSlots: make(chan struct{}, 4)}
}

func (op *nativeDefaultNamespaceOperation) validateActiveFrame() (err error) {
	if err = op.beginFrameBody(); err != nil {
		return err
	}
	defer op.endFrameBody()

	defer func() {
		if value := recover(); value != nil {
			op.poisonFrame(ErrNativeWikiNamespacePanic)
			panic(value)
		}
	}()
	if err = op.checkBinding(op.activeContext); err != nil {
		return err
	}
	return op.active.ValidateOutput(op.activeContext)
}

type nativeDefaultWebRecord struct {
	use     *webScopeUse
	ctx     context.Context
	id      string
	binding webDocumentBinding
}

func (op *nativeDefaultNamespaceOperation) beginFrameBody() error {
	if op == nil || op.owner == nil || op.finished.Load() {
		return ErrForbidden
	}
	s := op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if op.webPending != nil {
		s.poison = errors.Join(s.poison, ErrForbidden)
		return ErrForbidden
	}
	if s.phase != nativeA0Active || s.poison != nil || s.ctx.Err() != nil || s.namespaceUses == int(^uint(0)>>1) {
		return errors.Join(ErrNativeWikiNamespaceExpired, s.poison, s.ctx.Err())
	}
	s.namespaceUses++
	return nil
}

func (op *nativeDefaultNamespaceOperation) endFrameBody() {
	if op == nil || op.owner == nil {
		return
	}
	s := op.owner.state
	s.mu.Lock()
	if s.namespaceUses > 0 {
		s.namespaceUses--
	} else {
		s.poison = errors.Join(s.poison, ErrForbidden)
	}
	s.mu.Unlock()
	s.signal()
}

func (op *nativeDefaultNamespaceOperation) poisonFrame(cause error) {
	if op == nil || op.owner == nil || cause == nil {
		return
	}
	s := op.owner.state
	s.mu.Lock()
	s.poison = errors.Join(s.poison, cause)
	s.mu.Unlock()
}

func beginNativeDefaultWebRecord(use *webScopeUse, ctx context.Context, s *WebKnowledgeReadScope, id string, binding webDocumentBinding) (*nativeDefaultWebRecord, error) {
	if s.nativeDefault == nil {
		return nil, nil
	}
	op := s.nativeDefault
	if use == nil || use.scope != s || use.issued != use {
		return nil, ErrForbidden
	}
	if err := op.checkBinding(ctx); err != nil {
		op.poisonFrame(err)
		return nil, err
	}
	expected, exists := op.expectedDocs[id]
	if !exists || expected != binding {
		op.poisonFrame(ErrForbidden)
		return nil, ErrForbidden
	}
	state := op.owner.state
	state.mu.Lock()

	if state.phase != nativeA0Active || state.current != nil || state.driverInFlight != 0 || state.namespaceUses == 0 || op.activeUse != use || state.poison != nil || op.webPending != nil {
		cause := errors.Join(ErrForbidden, state.poison)
		state.mu.Unlock()
		return nil, cause
	}
	if op.webEvents == ^uint64(0) {
		state.poison = errors.Join(state.poison, ErrForbidden)
		state.mu.Unlock()
		return nil, ErrForbidden
	}
	op.webEvents++
	record := &nativeDefaultWebRecord{use, ctx, id, binding}
	op.webPending = record
	state.mu.Unlock()
	state.signal()
	return record, nil
}

func finishNativeDefaultWebRecord(s *WebKnowledgeReadScope, record *nativeDefaultWebRecord, result *error) {
	value := recover()
	if record == nil {
		if value != nil {
			panic(value)
		}
		return
	}
	op := s.nativeDefault
	state := op.owner.state
	state.mu.Lock()
	if op.webPending != record || record.use.scope != s || state.namespaceUses == 0 {
		state.poison = errors.Join(state.poison, ErrForbidden)
		*result = errors.Join(*result, ErrForbidden)
	} else {
		op.webPending = nil
	}
	if value != nil {
		state.poison = errors.Join(state.poison, ErrNativeWikiNamespacePanic)
	}
	if *result != nil {
		state.poison = errors.Join(state.poison, *result)
	}
	if state.phase != nativeA0Active {
		state.poison = errors.Join(state.poison, ErrNativeWikiNamespaceExpired, state.ctx.Err())
	}
	*result = errors.Join(*result, state.poison)
	state.mu.Unlock()
	if value != nil {
		panic(value)
	}
}

func (op *nativeDefaultNamespaceOperation) validateOriginalScope(ctx context.Context) (err error) {
	if op.d1 != nil && ctx == nil {
		return ErrNativeWikiNamespaceNilContext
	}
	use, err := op.beginNativeReservationUse()
	if err != nil {
		return err
	}
	if op.d1 != nil {
		state := op.owner.state
		state.mu.Lock()
		valid := state.rootRead && state.phase == nativeA0Active && state.poison == nil && state.ctx.Err() == nil && ctx.Err() == nil && ctx.Value(nativeA0FrameKey{}) == state.identity && ctx.Value(nativeA0CallKey{}) == nil && state.current == nil && !state.rootBusy && !state.pendingBegin && op.webPending == nil && op.d1.originalUse == nil && state.namespaceUses == 0
		if !valid {
			cause := errors.Join(state.poison, state.releaseErr, state.ctx.Err(), ctx.Err())
			state.mu.Unlock()
			use.finish()
			return errors.Join(ErrNativeWikiNamespaceExpired, cause)
		}
		op.d1.originalUse = use
		state.namespaceUses++
		state.mu.Unlock()
		defer func() {
			// The data-owner use ends before the resource-owner barrier drops.
			err = errors.Join(err, use.valid(op.scope))
			use.finish()
			state.mu.Lock()
			if op.d1.originalUse == use && state.namespaceUses > 0 {
				op.d1.originalUse = nil
				state.namespaceUses--
			} else {
				state.poison = errors.Join(state.poison, ErrForbidden)
			}
			err = errors.Join(err, state.poison, state.ctx.Err(), ctx.Err())
			state.mu.Unlock()
			state.signal()
		}()
		if err := op.chargeD1ScopeCopies(); err != nil {
			return err
		}
		return op.newOriginalScratchScope().ValidateOutput(ctx)
	}
	defer use.finish()
	return op.scope.validateOutputAdmitted(use, ctx)
}

type nativeDefaultMaterialRecords struct{ expected, observed map[string]string }

func (op *nativeDefaultNamespaceOperation) beginActiveScopeUse(use *webScopeUse) error {
	if op == nil || op.owner == nil || op.finished.Load() || use == nil || use.issued != use || use.scope != op.active {
		return ErrForbidden
	}
	state := op.owner.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.phase != nativeA0Active || state.poison != nil || state.ctx.Err() != nil {
		return errors.Join(ErrNativeWikiNamespaceExpired, state.poison, state.ctx.Err())
	}
	if op.activeUse != nil || op.webPending != nil {
		state.poison = errors.Join(state.poison, ErrNativeWikiNamespaceBusy)
		return ErrNativeWikiNamespaceBusy
	}
	op.activeUse = use
	state.namespaceUses++
	return nil
}

func (op *nativeDefaultNamespaceOperation) endActiveScopeUse(use *webScopeUse) {
	if op == nil || op.owner == nil {
		return
	}
	state := op.owner.state
	state.mu.Lock()
	if op.activeUse != use || state.namespaceUses == 0 {
		state.poison = errors.Join(state.poison, ErrForbidden)
	} else {
		if op.webPending != nil {
			state.poison = errors.Join(state.poison, ErrForbidden)
			op.webPending = nil
		}
		op.activeUse = nil
		state.namespaceUses--
	}
	state.mu.Unlock()
	state.signal()
}
