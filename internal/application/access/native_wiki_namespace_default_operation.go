package access

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Private namespace-only N1. No production caller, output adapter, source
// issuer, bounded material transport, D header or N2 page proof uses this.
type (
	nativeDefaultNamespaceRequest struct {
		KB      string
		Sources []string
	}
	nativeDefaultNamespaceCompletion struct{ identity byte }
	nativeDefaultNamespaceOperation  struct {
		d1                                 *nativeD1NamespaceParent
		namespaceChecked, namespaceRunning atomic.Bool
		completing                         atomic.Bool
		activeUse                          *webScopeUse
		webPending                         *nativeDefaultWebRecord
		webEvents                          uint64
		original                           context.Context
		root                               *gorm.DB
		request                            nativeDefaultNamespaceRequest
		scope                              *WebKnowledgeReadScope
		workspaces                         *WebWorkspaceAccess
		resolver                           *WebWorkspaceAccessResolver
		reservation                        *webScopeReservation
		legacy                             *types.NativeDefaultLegacyObservationBinding
		completion                         *nativeDefaultNamespaceCompletion
		owner                              *nativeWikiNamespaceA0Owner
		active                             *WebKnowledgeReadScope
		activeContext                      context.Context
		users                              WebUserLookup
		members                            WebMembershipLookup
		tenants                            WebTenantLookup
		kbs                                WebKnowledgeLookup
		documents                          WebDocumentLookup
		services                           [5]any
		grantIdentity                      types.WikiReadGrantIdentity
		originKBs                          map[string]uint64
		expectedMaterials                  map[string]string
		expectedDocs                       map[string]webDocumentBinding
		initialWebVersion                  uint64
		originWorkspace                    nativeDefaultWorkspaceIdentity
		originScopePointer                 *types.KnowledgeScope
		activeWorkspace                    *WebWorkspaceAccess
		activeResolver                     *WebWorkspaceAccessResolver
		originSelections                   map[string]WebDocumentSelection
		finished                           atomic.Bool
	}
)

func prepareNativeDefaultWebNamespace(ctx context.Context, root *gorm.DB, request nativeDefaultNamespaceRequest) (op *nativeDefaultNamespaceOperation, err error) {
	return prepareNativeDefaultWebNamespaceMode(ctx, root, request, false)
}
func prepareNativeDefaultWebNamespaceD1(ctx context.Context, root *gorm.DB, request nativeDefaultNamespaceRequest) (*nativeDefaultNamespaceOperation, error) {
	return prepareNativeDefaultWebNamespaceMode(ctx, root, request, true)
}
func prepareNativeDefaultWebNamespaceMode(ctx context.Context, root *gorm.DB, request nativeDefaultNamespaceRequest, d1 bool) (op *nativeDefaultNamespaceOperation, err error) {
	if err = types.CheckNativeWikiNamespaceNPlainContext(ctx); err != nil {
		return nil, err
	}
	scope, strict, err := extractWebKnowledgeReadScope(ctx)
	if err != nil || !strict || scope == nil || scope.policy != nil || scope.workspaces == nil || scope.workspaces.resolver == nil || scope.workspaces.resolver.knowledgePolicy != nil {
		return nil, errors.Join(err, ErrForbidden)
	}
	if ctx.Value(types.WebWorkspaceAccessContextKey) != scope.workspaces || request.KB == "" || len(request.Sources) > 4096 {
		return nil, ErrForbidden
	}
	execution, _ := types.TenantIDFromContext(ctx)
	if execution != scope.workspaces.caller.TenantID && execution != scope.kbs[request.KB] {
		return nil, ErrForbidden
	}
	seen := map[string]bool{}
	for _, id := range request.Sources {
		if id == "" || seen[id] {
			return nil, ErrForbidden
		}
		seen[id] = true
	}
	resolver := scope.workspaces.resolver
	services := [5]any{resolver.Users, resolver.Members, resolver.Tenants, scope.lookup, scope.documents}
	if _, err = nativeA0Root(root); err != nil {
		return nil, err
	}
	for index, value := range services {
		if !nativeA0NominalService(value, NativeWikiNamespaceA0Role(index+1)) {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
		checker, ok := value.(interface{ CheckNativeWikiNamespaceNRoot(*gorm.DB) error })
		if !ok {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
		if err = checker.CheckNativeWikiNamespaceNRoot(root); err != nil {
			return nil, err
		}
	}
	if ctx.Value(nativeA0CallKey{}) != nil || ctx.Value(nativeA0FrameKey{}) != nil || root.Statement.Context != context.Background() {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	dialect, valid := root.Dialector.(*sqlite.Dialector)
	raw, _ := nativeA0Root(root)
	if !valid || dialect == nil || (dialect.DriverName != "" && dialect.DriverName != "sqlite3") || dialect.Conn != nil && dialect.Conn != raw {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	inventory, err := types.CaptureNativeWikiKBGuardInventory(root)
	if err != nil {
		return nil, err
	}
	if err = inventory.Check(root, true); err != nil {
		return nil, err
	}
	identity, err := WikiReadIdentity(ctx)
	if err != nil {
		return nil, err
	}
	scope.observedMu.Lock()
	incomplete := scope.coverageIncomplete
	scope.observedMu.Unlock()
	if incomplete {
		return nil, ErrWebKnowledgeCoverageIncomplete
	}
	var parent *nativeD1NamespaceParent
	if d1 {
		parent, err = newNativeD1Parent(ctx, scope, request)
		if err != nil {
			return nil, err
		}
		defer func() {
			if op == nil {
				parent.cancel()
			}
		}()
	} else {
		if err = nativeDefaultOriginalLiveAdmission(scope, ctx); err != nil {
			return nil, err
		}
	}
	reservation, err := scope.tryReserveNativeScope()
	if err != nil {
		return nil, err
	}
	legacy, err := types.ReserveNativeDefaultLegacyObservations(ctx)
	if err != nil {
		return nil, errors.Join(err, reservation.release(scope))
	}
	op = &nativeDefaultNamespaceOperation{original: ctx, root: root, request: nativeDefaultNamespaceRequest{request.KB, slices.Clone(request.Sources)}, scope: scope, workspaces: scope.workspaces, resolver: resolver, reservation: reservation, legacy: legacy, completion: &nativeDefaultNamespaceCompletion{1}, services: services, grantIdentity: identity}
	if parent != nil {
		op.d1 = parent
		parent.op = op
	}
	op.originWorkspace = captureNativeDefaultWorkspace(scope.workspaces)
	op.originScopePointer = scope.workspaces.scope
	op.originKBs = cloneNativeMap(scope.kbs)
	op.originSelections = cloneNativeSelections(scope.selections)
	reservation.parentCompletion = op.completion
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
	forkContext := ctx
	if parent != nil {
		forkContext = parent.base
	}
	fork, err := legacy.Fork(forkContext)
	if err != nil {
		return op, err
	}
	if parent != nil {
		parent.fork = fork
		parent.inventory = inventory
		if err = op.openD1Prefix(); err != nil {
			return op, err
		}
		fork = parent.ctx
		if err = scope.workspaces.revalidateD1(fork, parent); err != nil {
			return op, err
		}
	}
	if err = op.validateOriginalScope(fork); err != nil {
		return op, err
	}
	if err = op.captureOriginalNamespace(fork); err != nil {
		return op, err
	}
	if parent != nil {
		err = op.checkD1ReleasedLegacy(fork)
	} else {
		err = legacy.CheckReleased(root, ctx)
	}
	if err != nil {
		return op, err
	}
	if parent != nil {
		if err = op.closeD1Prefix(nil); err != nil {
			return op, err
		}
		if err = parent.advanceOrdinaryFrame(); err != nil {
			return op, err
		}
		fork = parent.fork
	}
	if err = op.openNamespaceFrame(fork, inventory); err != nil {
		return op, err
	}
	return op, nil
}

func (op *nativeDefaultNamespaceOperation) captureOriginalNamespace(ctx context.Context) error {
	if err := op.chargeD1ScopeCopies(); err != nil {
		return err
	}
	scratch := op.newOriginalScratchScope()
	if err := scratch.CheckKnowledgeBase(ctx, op.request.KB, op.originKBs[op.request.KB]); err != nil {
		return err
	}
	if err := scratch.CheckSourceDocuments(ctx, op.request.KB, op.request.Sources); err != nil {
		return err
	}
	if err := scratch.ValidateOutput(ctx); err != nil {
		return err
	}
	scratch.observedMu.Lock()
	if op.d1 != nil {
		var bytes uint64
		for id, b := range scratch.observed {
			bytes += uint64(len(id)+len(b.kb)) + 256
		}
		for id, stamp := range scratch.nativeMaterials.observed {
			bytes += uint64(len(id)+len(stamp)) + 128
		}
		s := op.owner.state
		s.mu.Lock()
		err := op.d1.reserveEncoded(2 * bytes)
		s.poison = s.poisonJoin(46, err)
		s.mu.Unlock()
		if err != nil {
			scratch.observedMu.Unlock()
			return err
		}
	}
	op.expectedDocs = cloneNativeMap(scratch.observed)
	op.expectedMaterials = cloneNativeMap(scratch.nativeMaterials.observed)
	op.initialWebVersion = scratch.observationVersion
	scratch.observedMu.Unlock()
	return nil
}

func (op *nativeDefaultNamespaceOperation) checkNamespace() (err error) {
	if op == nil || op.finished.Load() || op.owner == nil || op.active == nil {
		return ErrForbidden
	}
	if !op.namespaceRunning.CompareAndSwap(false, true) {
		op.poisonFrame(ErrNativeWikiNamespaceBusy)
		return ErrNativeWikiNamespaceBusy
	}
	if err = op.beginFrameBody(); err != nil {
		op.namespaceRunning.Store(false)
		return err
	}
	defer func() {
		value := recover()
		if value != nil {
			err = errors.Join(err, ErrNativeWikiNamespacePanic)
		}
		if err == nil {
			op.namespaceChecked.Store(true)
		} else {
			op.poisonFrame(err)
		}
		op.namespaceRunning.Store(false)
		op.endFrameBody()
		if value != nil {
			panic(value)
		}
	}()
	if err = op.checkBinding(op.activeContext); err != nil {
		return err
	}
	if err = op.active.CheckKnowledgeBase(op.activeContext, op.request.KB, op.originKBs[op.request.KB]); err != nil {
		return err
	}
	return op.active.CheckSourceDocuments(op.activeContext, op.request.KB, op.request.Sources)
}

func (op *nativeDefaultNamespaceOperation) checkBinding(ctx context.Context) error {
	if op == nil || op.finished.Load() || op.scope == nil || op.scope.workspaces != op.workspaces || op.workspaces.resolver != op.resolver || op.scope.policy != nil || op.resolver.knowledgePolicy != nil {
		return ErrForbidden
	}
	if err := op.chargeD1WorkspaceIdentity(op.workspaces); err != nil {
		return err
	}
	if op.active != nil {
		if err := op.chargeD1WorkspaceIdentity(op.activeWorkspace); err != nil {
			return err
		}
	}
	if op.workspaces.scope != op.originScopePointer || !reflect.DeepEqual(captureNativeDefaultWorkspace(op.workspaces), op.originWorkspace) {
		return ErrForbidden
	}
	if !reflect.DeepEqual(op.scope.kbs, op.originKBs) || !reflect.DeepEqual(op.scope.selections, op.originSelections) {
		return ErrForbidden
	}
	current := [5]any{op.resolver.Users, op.resolver.Members, op.resolver.Tenants, op.scope.lookup, op.scope.documents}
	for index, value := range current {
		if !nativeA0NominalService(value, NativeWikiNamespaceA0Role(index+1)) || value != op.services[index] {
			return ErrForbidden
		}
		checker, ok := value.(interface{ CheckNativeWikiNamespaceNRoot(*gorm.DB) error })
		if !ok {
			return ErrForbidden
		}
		if err := checker.CheckNativeWikiNamespaceNRoot(op.root); err != nil {
			return err
		}
	}

	var originalUse *webScopeUse
	if op.d1 != nil && op.owner != nil {
		state := op.owner.state
		state.mu.Lock()
		originalUse = op.d1.originalUse
		state.mu.Unlock()
	}
	if originalUse != nil {
		if originalUse.ownerReservation != op.reservation || originalUse.parentCompletion != op.completion {
			op.poisonFrame(ErrForbidden)
			return ErrForbidden
		}
		if err := originalUse.valid(op.scope); err != nil {
			op.poisonFrame(err)
			return err
		}
	} else if err := op.reservation.check(op.scope); err != nil {
		return err
	}
	if err := op.legacy.CheckOrigin(op.original); err != nil {
		return err
	}
	identity, err := WikiReadIdentity(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(identity, op.grantIdentity) {
		return ErrForbidden
	}
	rootD1 := op.d1 != nil && op.owner != nil && op.owner.state.rootRead
	rootContext := rootD1 && ctx.Value(types.WebKnowledgeAccessContextKey) == op.scope && ctx.Value(types.WebWorkspaceAccessContextKey) == op.workspaces
	if rootD1 && !rootContext {
		return ErrForbidden
	}
	if op.active != nil && ctx != op.original && !rootContext && (ctx.Value(types.WebKnowledgeAccessContextKey) != op.active || ctx.Value(types.WebWorkspaceAccessContextKey) != op.active.workspaces) {
		return ErrForbidden
	}
	if op.active != nil {
		if op.active.workspaces != op.activeWorkspace || op.activeWorkspace.resolver != op.activeResolver || op.active.policy != nil || op.activeResolver.knowledgePolicy != nil || !reflect.DeepEqual(captureNativeDefaultWorkspace(op.activeWorkspace), op.originWorkspace) || !reflect.DeepEqual(op.active.kbs, op.originKBs) || !reflect.DeepEqual(op.active.selections, op.originSelections) {
			return ErrForbidden
		}
		activeValues := [5]any{op.activeResolver.Users, op.activeResolver.Members, op.activeResolver.Tenants, op.active.lookup, op.active.documents}
		expected := [5]any{op.users, op.members, op.tenants, op.kbs, op.documents}
		if rootD1 {
			r := op.d1.frameReaders
			expected = [5]any{r.users, r.members, r.tenants, r.kbs, r.documents}
		}
		for i, value := range activeValues {
			if !nativeDefaultExactFacade(value, NativeWikiNamespaceA0Role(i+1)) || value != expected[i] {
				return ErrForbidden
			}
			checker, ok := value.(interface{ CheckNativeWikiNamespaceNOriginalProfile(*gorm.DB) error })
			if !ok {
				return ErrForbidden
			}
			if err := checker.CheckNativeWikiNamespaceNOriginalProfile(op.root); err != nil {
				return err
			}
		}
	}
	return op.workspaces.MatchesContext(ctx)
}

func (op *nativeDefaultNamespaceOperation) abort(cause error) error {
	if op == nil {
		return cause
	}
	var err error
	if op.owner != nil {
		state := op.owner.state
		state.mu.Lock()
		quarantined := state.quarantined
		if quarantined {
			err = errors.Join(state.poison, state.releaseErr, ErrNativeWikiNamespaceReleaseUnconfirmed)
		}
		state.mu.Unlock()
		if !quarantined {
			err = op.owner.close(false, cause)
		}
	}
	// Data-only abort may release reservations even after quarantine. It never
	// performs a fresh read or turns release uncertainty into successful output.
	if errors.Is(err, ErrNativeWikiNamespaceReleaseUnconfirmed) {
		op.scope.RecordCoverageFailure()
		op.legacy.Quarantine()
		op.finished.Store(true)
		return err
	}
	if cause != nil || err != nil {
		op.scope.RecordCoverageFailure()
	}
	if op.legacy != nil {
		op.legacy.Abort()
	}
	if op.reservation != nil {
		err = errors.Join(err, op.reservation.release(op.scope))
	}
	op.finished.Store(true)
	if op.d1 != nil {
		op.d1.cancel()
	}
	return err
}

func (op *nativeDefaultNamespaceOperation) openNamespaceFrame(ctx context.Context, inventory *types.NativeWikiKBGuardInventory) error {
	return op.openNamespaceLifetime(ctx, inventory, false)
}

func (op *nativeDefaultNamespaceOperation) openNamespaceLifetime(ctx context.Context, inventory *types.NativeWikiKBGuardInventory, rootRead bool) error {
	if op.d1 != nil {
		if err := op.requireD1PriorRelease(); err != nil {
			return err
		}
	}
	root := op.root
	if op.d1 != nil {
		if err := op.d1.reserveEncoded(4096); err != nil {
			return err
		}
	}
	pool, err := nativeA0Root(root)
	if err != nil {
		return err
	}
	dialect, ok := root.Dialector.(*sqlite.Dialector)
	if !ok || dialect == nil || root.Statement.Context != context.Background() || (dialect.DriverName != "" && dialect.DriverName != "sqlite3") || dialect.Conn != nil && dialect.Conn != pool {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	limited, cancel := context.WithTimeout(ctx, 5*time.Second)
	life, end := context.WithCancel(context.Background())
	state := &nativeA0State{phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel, lifetime: life, endLifetime: end, ready: make(chan struct{}), release: make(chan struct{}), changed: make(chan struct{}), done: make(chan struct{})}
	if op.d1 != nil {
		state.d1 = op.d1
		state.rootRead = rootRead
		if rootRead {
			state.d1Requests = make(chan *nativeD1TxRequest)
		}
	}
	gate := make(chan struct{})
	state.constructGate = gate
	state.identity = &nativeA0Identity{state, state.token, 1}
	state.ctx = context.WithValue(limited, nativeA0FrameKey{}, state.identity)
	state.initDenials()
	provenance := &nativeA0Provenance{protocol: types.NativeWikiNamespaceProtocolN, identity: state.identity, root: root, rootPool: pool, rootConfig: root.Config, dialect: dialect, driverName: dialect.DriverName, dsn: dialect.DSN, dialectConn: dialect.Conn, n: &nativeDefaultNamespaceProfile{inventory: inventory, services: op.services, identity: op.grantIdentity, original: op.original, check: op}}
	provenance.n.d1 = op.d1
	owner := &nativeWikiNamespaceA0Owner{identity: state.identity, state: state, provenance: provenance, grace: nativeA0CleanupGrace}
	priorOwner := op.owner
	if op.d1 != nil {
		if err := op.d1.claimOwner(priorOwner, owner); err != nil {
			return err
		}
	}
	op.owner = owner
	gateOpened := false
	go state.ownResources(pool)
	defer func() {
		if !gateOpened {
			cancel()
			close(gate)
		}
	}()
	frame := root.Session(&gorm.Session{NewDB: true, Context: state.ctx, Initialized: true}).Session(&gorm.Session{})
	hidden := &nativeA0Pool{state, provenance}
	frame.Config.ConnPool = hidden
	frame.Statement.ConnPool = hidden
	frame.Statement.DB = frame
	provenance.frameConfig = frame.Config
	owner.frame = frame
	userFactory, ok := op.services[0].(interface {
		NativeWikiNamespaceNUsers(*gorm.DB) (WebUserLookup, error)
	})
	if !ok {
		return ErrForbidden
	}
	memberFactory, ok := op.services[1].(interface {
		NativeWikiNamespaceNMembers(*gorm.DB) (WebMembershipLookup, error)
	})
	if !ok {
		return ErrForbidden
	}
	tenantFactory, ok := op.services[2].(interface {
		NativeWikiNamespaceNTenants(*gorm.DB) (WebTenantLookup, error)
	})
	if !ok {
		return ErrForbidden
	}
	kbFactory, ok := op.services[3].(interface {
		NativeWikiNamespaceNKBs(*gorm.DB) (WebKnowledgeLookup, error)
	})
	if !ok {
		return ErrForbidden
	}
	documentFactory, ok := op.services[4].(interface {
		NativeWikiNamespaceNDocuments(*gorm.DB) (WebDocumentLookup, error)
	})
	if !ok {
		return ErrForbidden
	}
	if op.users, err = userFactory.NativeWikiNamespaceNUsers(frame); err != nil {
		return err
	}
	if op.members, err = memberFactory.NativeWikiNamespaceNMembers(frame); err != nil {
		return err
	}
	if op.tenants, err = tenantFactory.NativeWikiNamespaceNTenants(frame); err != nil {
		return err
	}
	if op.kbs, err = kbFactory.NativeWikiNamespaceNKBs(frame); err != nil {
		return err
	}
	if op.documents, err = documentFactory.NativeWikiNamespaceNDocuments(frame); err != nil {
		return err
	}
	active := state.ctx
	if !rootRead {
		if err = op.chargeD1ScopeCopies(); err != nil {
			return err
		}
		active = op.constructActiveScope(state.ctx)
	}
	var enrolled context.Context
	if op.d1 != nil {
		enrolled, err = types.EnrollNativeWikiNamespaceND1Context(active, inventory, op.d1.phase)
	} else {
		enrolled, err = types.EnrollNativeWikiNamespaceNContext(active, inventory)
	}
	if err != nil {
		return err
	}
	state.ctx = enrolled
	frame.Statement.Context = enrolled
	attached, err := types.AttachNativeWikiNamespaceNFrame(frame, inventory)
	if err != nil {
		return err
	}
	frame.Config = attached.Config
	frame.Statement = attached.Statement
	frame.Statement.DB = frame
	provenance.frameConfig = frame.Config
	op.activeContext = enrolled
	if op.d1 != nil {
		op.d1.ctx = enrolled
		op.d1.readers = nativeD1NamespaceReaders{op.users, op.members, op.tenants, op.kbs, op.documents}
		if !rootRead {
			op.d1.frameReaders = op.d1.readers
		}
	}
	close(gate)
	gateOpened = true
	select {
	case <-state.ready:
		state.mu.Lock()
		cause := state.initErr
		phase := state.phase
		state.mu.Unlock()
		if cause != nil || phase != nativeA0Constructing {
			return errors.Join(cause, owner.close(false, cause))
		}
	case <-limited.Done():
		return owner.close(false, limited.Err())
	}
	state.mu.Lock()
	state.inventory = true
	state.mu.Unlock()
	return owner.activate()
}

func nativeDefaultOriginalLiveAdmission(scope *WebKnowledgeReadScope, ctx context.Context) error {
	use, err := scope.beginWebScopeUse()
	if err != nil {
		return err
	}
	defer use.finish()
	return scope.workspaces.Revalidate(ctx)
}
