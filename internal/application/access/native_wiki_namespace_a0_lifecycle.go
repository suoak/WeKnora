package access

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/types"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

var (
	ErrNativeWikiNamespaceNilContext          = errors.New("native wiki namespace nil context")
	ErrNativeWikiNamespaceUnsupportedProfile  = errors.New("native wiki namespace profile unsupported")
	ErrNativeWikiNamespaceUnsupportedTerminal = errors.New("native wiki namespace terminal unsupported")
	ErrNativeWikiNamespaceExpired             = errors.New("native wiki namespace lifetime expired")
	ErrNativeWikiNamespaceBusy                = errors.New("native wiki namespace call busy")
	ErrNativeWikiNamespaceReleaseUnconfirmed  = errors.New("native wiki namespace release unconfirmed")
	ErrNativeWikiNamespacePanic               = errors.New("native wiki namespace native read panicked")
)

type NativeWikiNamespaceA0Role uint8

const (
	NativeWikiNamespaceA0Users NativeWikiNamespaceA0Role = iota + 1
	NativeWikiNamespaceA0Members
	NativeWikiNamespaceA0Tenants
	NativeWikiNamespaceKBs
	NativeWikiNamespaceDocuments
)

const (
	nativeA0OperationLimit   = 5 * time.Second
	nativeA0CleanupGrace     = 2 * time.Second
	maxQueriesPerCall        = 1
	maxRegisteredRowsPerCall = 1
)

type nativeA0Phase uint8

const (
	nativeA0Constructing nativeA0Phase = iota
	nativeA0Active
	nativeA0Closing
	nativeA0Quarantined
	nativeA0Closed
)

type (
	nativeA0CallKey  struct{}
	nativeA0FrameKey struct{}
	nativeA0Token    struct{ identity byte }
)

// Issued once for a never-reused owner/frame. Generation 1 is meaningful only
// with this unique token and exact state; A0 has no next frame or retry API.
type nativeA0Identity struct {
	state      *nativeA0State
	token      *nativeA0Token
	generation uint64
}

func nativeA0IdentityValid(s *nativeA0State, identity *nativeA0Identity) bool {
	return s != nil && identity != nil && identity == s.identity && identity.state == s &&
		identity.token != nil && identity.token == s.token && identity.generation == 1
}

// Cleanup has exclusive executable ownership of its raw Tx, dedicated Conn,
// query children and isolated denial DBs. Authority contexts deliberately retain
// scope/resolver/inventory/query ancestry; this is NOT transitive Go-object
// non-reachability. The sole finalizer never dispatches retained policy/service/
// factory/observation code, queries/closes the shared root, or acquires again.
type nativeA0State struct {
	d1                                          *nativeD1NamespaceParent
	rootRead                                    bool
	rootBusy                                    bool
	d1Requests                                  chan *nativeD1TxRequest
	mu                                          sync.Mutex
	phase                                       nativeA0Phase
	token                                       *nativeA0Token
	identity                                    *nativeA0Identity
	ctx                                         context.Context
	cancel                                      context.CancelFunc
	lifetime                                    context.Context
	endLifetime                                 context.CancelFunc
	conn                                        *sql.Conn
	tx                                          *sql.Tx
	deny, denyNil                               *sql.DB
	deniedRow, nilRow, canceledRow, deadlineRow *sql.Row
	current                                     *NativeWikiNamespaceA0Call
	driverInFlight                              int
	namespaceUses                               int
	inventory                                   bool
	poison                                      error
	initErr                                     error
	releaseErr                                  error
	commit                                      bool
	requested                                   bool
	quarantined                                 bool
	pendingAcquire, pendingBegin                bool
	constructGate                               <-chan struct{}
	ready, release, changed, done               chan struct{}
	// Bounded first-poison evidence recorded only on the nil->nonnil
	// transition. Fixed enums/scalars only, never text/handles/payloads.
	poisonSite                                uint8
	poisonClass                               uint32
	poisonCallRole                            uint8
	poisonLoadIndex, poisonLoadLen            uint16
	poisonStep                                uint8
	poisonHasCall, poisonRead, poisonReadTry  bool
	poisonIdentity, poisonLoad, poisonScan    bool
	poisonAfterQuery, poisonIssue, poisonComp bool
	poisonFin, poisonFinished                 bool
	poisonQueries, poisonDriver, poisonRows   uint64
}

// Fixed-site classification of the cause on the first nil->nonnil poison
// transition. Sentinel membership only; original error objects and join order
// are untouched and nothing here is exported or returned as authority.
func (s *nativeA0State) poisonJoin(site uint8, cause error) error {
	if cause == nil {
		return s.poison
	}
	if s.poison == nil {
		s.poisonSite = site
		s.poisonClass = nativeEnabledPoisonMask(cause)
		if c := s.current; c != nil && c.n != nil {
			s.poisonCallRole = uint8(c.role)
			if load := c.n.enabledLoad; load != nil {
				s.poisonLoad, s.poisonLoadIndex, s.poisonLoadLen = true, uint16(load.index), uint16(len(load.sequence))
			}
			if t := c.n.enabledStep; t != nil {
				s.poisonStep = uint8(t.kind)
			}
			s.poisonHasCall, s.poisonRead, s.poisonReadTry = true, c.n.read != nil, c.n.read != nil && c.n.read.attempted
			s.poisonIdentity, s.poisonScan = c.n.enabledIdentity != nil, c.n.enabledD1Scan != nil
			s.poisonAfterQuery, s.poisonIssue, s.poisonComp = c.n.enabledD1AfterQuery != nil, c.n.enabledD1Issue != nil, c.n.enabledCompletion != nil
			s.poisonFin, s.poisonFinished = c.finishing, c.finished
		}
		if d := s.d1; d != nil {
			s.poisonQueries, s.poisonDriver, s.poisonRows = d.queries, d.actualDriverQueries, d.registeredRows
		}
	}
	s.poison = errors.Join(s.poison, cause)
	return s.poison
}

// Provenance lives outside the cleanup object; only synchronous pure binding
// checks use it. It is NOT a transaction/namespace/source authorization grant.
type nativeA0Provenance struct {
	protocol        types.NativeWikiNamespaceProtocol
	n               *nativeDefaultNamespaceProfile
	kb              *nativeKBProfile
	identity        *nativeA0Identity
	root            *gorm.DB
	rootPool        *sql.DB
	rootConfig      *gorm.Config
	frameConfig     *gorm.Config
	services        [3]any
	dialect         *sqlite.Dialector
	driverName, dsn string
	dialectConn     gorm.ConnPool
}

type nativeA0Pool struct {
	state      *nativeA0State
	provenance *nativeA0Provenance
}

type nativeWikiNamespaceA0Owner struct {
	identity   *nativeA0Identity
	state      *nativeA0State
	provenance *nativeA0Provenance
	frame      *gorm.DB
	users      WebUserLookup
	members    WebMembershipLookup
	tenants    WebTenantLookup
	grace      time.Duration
}

// No exported constructor/activation/completion, runner or non-test caller.
// This restricted A0 supports only native User/Member/Tenant lookups: no KB,
// document, namespace scope, source approval, Wiki kernel or public route.
// Trusted immutable known-bootstrap callbacks/configuration are a prerequisite,
// NOT inferred from Callback.Get/names/code pointers. Extra manual callbacks,
// external-root I/O, asynchronous retention and configuration races cannot be
// certified here. Future reachable callers require a separate graph audit.
func newNativeWikiNamespaceA0(root *gorm.DB, users, members, tenants any) (*nativeWikiNamespaceA0Owner, error) {
	return newNativeWikiNamespaceA0Limits(root, users, members, tenants, nativeA0OperationLimit, nativeA0CleanupGrace)
}

func newNativeWikiNamespaceA0Limits(root *gorm.DB, users, members, tenants any, operation, grace time.Duration) (*nativeWikiNamespaceA0Owner, error) {
	pool, err := nativeA0Root(root)
	if err != nil {
		return nil, err
	}
	if root.Statement.Context != context.Background() || operation <= 0 || grace <= 0 {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	dialect, ok := root.Dialector.(*sqlite.Dialector)
	if !ok || dialect == nil || root.Config.PrepareStmt || root.Config.DryRun || root.Statement.SkipHooks ||
		root.Config.QueryFields || len(root.Config.Plugins) != 0 {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if dialect.DriverName != "" && dialect.DriverName != "sqlite3" {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if dialect.Conn != nil {
		connected, ok := dialect.Conn.(*sql.DB)
		if !ok || connected != pool {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
	}
	services := [3]any{users, members, tenants}
	for i, service := range services {
		if !nativeA0NominalService(service, NativeWikiNamespaceA0Role(i+1)) {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
		check, ok := service.(interface{ VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error })
		if !ok {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
		if err := check.VerifyNativeWikiNamespaceStoreDB(root); err != nil {
			return nil, err
		}
		var preflight error
		switch NativeWikiNamespaceA0Role(i + 1) {
		case NativeWikiNamespaceA0Users:
			p, ok := service.(interface{ CheckNativeWikiNamespaceA0UsersRoot(*gorm.DB) error })
			if !ok {
				return nil, ErrNativeWikiNamespaceUnsupportedProfile
			}
			preflight = p.CheckNativeWikiNamespaceA0UsersRoot(root)
		case NativeWikiNamespaceA0Members:
			p, ok := service.(interface{ CheckNativeWikiNamespaceA0MembersRoot(*gorm.DB) error })
			if !ok {
				return nil, ErrNativeWikiNamespaceUnsupportedProfile
			}
			preflight = p.CheckNativeWikiNamespaceA0MembersRoot(root)
		case NativeWikiNamespaceA0Tenants:
			p, ok := service.(interface{ CheckNativeWikiNamespaceA0TenantsRoot(*gorm.DB) error })
			if !ok {
				return nil, ErrNativeWikiNamespaceUnsupportedProfile
			}
			preflight = p.CheckNativeWikiNamespaceA0TenantsRoot(root)
		}
		if preflight != nil {
			return nil, preflight
		}
	}
	opCtx, cancel := context.WithTimeout(context.Background(), operation)
	life, endLife := context.WithCancel(context.Background())
	s := &nativeA0State{
		phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel,
		lifetime: life, endLifetime: endLife, ready: make(chan struct{}), release: make(chan struct{}),
		changed: make(chan struct{}), done: make(chan struct{}),
	}
	s.identity = &nativeA0Identity{state: s, token: s.token, generation: 1}
	s.ctx = context.WithValue(opCtx, nativeA0FrameKey{}, s.identity)
	s.initDenials()
	p := &nativeA0Provenance{
		protocol: types.NativeWikiNamespaceProtocolA0, identity: s.identity,
		root: root, rootPool: pool, rootConfig: root.Config, services: services,
		dialect: dialect, driverName: dialect.DriverName, dsn: dialect.DSN, dialectConn: dialect.Conn,
	}
	o := &nativeWikiNamespaceA0Owner{identity: s.identity, state: s, provenance: p, grace: grace}
	// Exactly ONE worker owns acquisition, Begin and finalization; no retries or
	// extra cleanup launches on timeout/repeated Close. The worker never queries
	// or closes the shared root, and forgets its root argument after acquisition.
	go s.ownResources(pool)
	select {
	case <-s.ready:
		s.mu.Lock()
		initErr := s.initErr
		phase := s.phase
		s.mu.Unlock()
		if initErr != nil || phase != nativeA0Constructing {
			return o, errors.Join(initErr, o.close(false, initErr))
		}
	case <-opCtx.Done():
		return o, o.close(false, opCtx.Err())
	}
	frame := root.Session(&gorm.Session{NewDB: true, Context: s.ctx, Initialized: true}).Session(&gorm.Session{})
	hidden := &nativeA0Pool{state: s, provenance: p}
	frame.Config.ConnPool, frame.Statement.ConnPool = hidden, hidden
	frame.Statement.DB = frame
	p.frameConfig = frame.Config
	o.frame = frame
	u, uok := users.(interface {
		NativeWikiNamespaceA0Users(*gorm.DB) (WebUserLookup, error)
	})
	m, mok := members.(interface {
		NativeWikiNamespaceA0Members(*gorm.DB) (WebMembershipLookup, error)
	})
	t, tok := tenants.(interface {
		NativeWikiNamespaceA0Tenants(*gorm.DB) (WebTenantLookup, error)
	})
	if !uok || !mok || !tok {
		return o, o.close(false, ErrNativeWikiNamespaceUnsupportedProfile)
	}
	if o.users, err = u.NativeWikiNamespaceA0Users(frame); err == nil {
		o.members, err = m.NativeWikiNamespaceA0Members(frame)
	}
	if err == nil {
		o.tenants, err = t.NativeWikiNamespaceA0Tenants(frame)
	}
	if err != nil {
		return o, o.close(false, err)
	}
	s.mu.Lock()
	s.inventory = o.users != nil && o.members != nil && o.tenants != nil
	s.mu.Unlock()
	return o, nil
}

func nativeA0Root(root *gorm.DB) (*sql.DB, error) {
	if root == nil || root.Config == nil || root.Statement == nil || root.Statement.Context == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := root.Statement.Context.Err(); err != nil {
		return nil, err
	}
	if root.Error != nil {
		return nil, root.Error
	}
	p, ok := root.Statement.ConnPool.(*sql.DB)
	c, cok := root.Config.ConnPool.(*sql.DB)
	if !ok || !cok || p == nil || p != c {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	return p, nil
}

func nativeA0NominalService(service any, role NativeWikiNamespaceA0Role) bool {
	t := reflect.TypeOf(service)
	if t == nil || t.Kind() != reflect.Pointer || reflect.ValueOf(service).IsNil() {
		return false
	}
	name := ""
	switch role {
	case NativeWikiNamespaceA0Users:
		name = "userService"
	case NativeWikiNamespaceA0Members:
		name = "tenantMemberService"
	case NativeWikiNamespaceA0Tenants:
		name = "tenantService"
	case NativeWikiNamespaceKBs:
		name = "knowledgeBaseService"
	case NativeWikiNamespaceDocuments:
		name = "knowledgeService"
	default:
		return false
	}
	return t.Elem().PkgPath() == "github.com/Tencent/WeKnora/internal/application/service" && t.Elem().Name() == name
}

// Deny-only constructing plumbing, no owner/pool getter or activation ability.
func CheckNativeWikiNamespaceA0ServiceFactory(frame *gorm.DB, role NativeWikiNamespaceA0Role, service any) error {
	p, err := nativeA0Binding(frame)
	if err != nil {
		return err
	}
	if role < NativeWikiNamespaceA0Users || role > NativeWikiNamespaceA0Tenants || (p.provenance.kb != nil || p.provenance.n != nil) || !nativeA0NominalService(service, role) || p.provenance.services[int(role)-1] != service {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	check, ok := service.(interface{ VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error })
	if !ok {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := check.VerifyNativeWikiNamespaceStoreDB(p.provenance.root); err != nil {
		return err
	}
	p.state.mu.Lock()
	constructing := p.state.phase == nativeA0Constructing && p.state.ctx.Err() == nil
	p.state.mu.Unlock()
	if !constructing {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

func CheckNativeWikiNamespaceA0ServiceRead(frame *gorm.DB, role NativeWikiNamespaceA0Role, service any) error {
	p, err := nativeA0Binding(frame)
	if err != nil {
		return err
	}
	if role < NativeWikiNamespaceA0Users || role > NativeWikiNamespaceA0Tenants || (p.provenance.kb != nil || p.provenance.n != nil) || !nativeA0NominalService(service, role) || p.provenance.services[int(role)-1] != service {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	check, ok := service.(interface{ VerifyNativeWikiNamespaceStoreDB(*gorm.DB) error })
	if !ok {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := check.VerifyNativeWikiNamespaceStoreDB(p.provenance.root); err != nil {
		return err
	}
	var profileErr error
	switch role {
	case NativeWikiNamespaceA0Users:
		profileErr = service.(interface{ CheckNativeWikiNamespaceA0UsersRoot(*gorm.DB) error }).CheckNativeWikiNamespaceA0UsersRoot(p.provenance.root)
	case NativeWikiNamespaceA0Members:
		profileErr = service.(interface{ CheckNativeWikiNamespaceA0MembersRoot(*gorm.DB) error }).CheckNativeWikiNamespaceA0MembersRoot(p.provenance.root)
	case NativeWikiNamespaceA0Tenants:
		profileErr = service.(interface{ CheckNativeWikiNamespaceA0TenantsRoot(*gorm.DB) error }).CheckNativeWikiNamespaceA0TenantsRoot(p.provenance.root)
	}
	if profileErr != nil {
		return profileErr
	}
	p.state.mu.Lock()
	active := p.state.phase == nativeA0Active
	p.state.mu.Unlock()
	if !active {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

// Repository factories cannot manufacture a role/facade; they require the
// attested constructing frame and exact actual original root identity.
func CheckNativeWikiNamespaceA0RepositoryFactory(frame, originalRoot *gorm.DB) error {
	p, err := nativeA0Binding(frame)
	if err != nil {
		return err
	}
	root, err := nativeA0Root(originalRoot)
	if err != nil {
		return err
	}
	if root != p.provenance.rootPool {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	p.state.mu.Lock()
	ok := p.state.phase == nativeA0Constructing && p.state.ctx.Err() == nil
	p.state.mu.Unlock()
	if !ok {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

func nativeA0Binding(frame *gorm.DB) (*nativeA0Pool, error) {
	if frame == nil || frame.Config == nil || frame.Statement == nil || frame.Statement.Context == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := frame.Statement.Context.Err(); err != nil {
		return nil, err
	}
	if frame.Error != nil {
		return nil, frame.Error
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.state == nil || p.provenance == nil || frame.Statement.DB != frame || frame.Config.ConnPool != p || frame.Config != p.provenance.frameConfig ||
		!nativeA0IdentityValid(p.state, p.provenance.identity) ||
		frame.Statement.Context != p.state.ctx || frame.Statement.Context.Value(nativeA0FrameKey{}) != p.state.identity {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	root, err := nativeA0Root(p.provenance.root)
	if err != nil {
		return nil, err
	}
	if root != p.provenance.rootPool || p.provenance.root.Config != p.provenance.rootConfig {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	dialect, ok := p.provenance.root.Dialector.(*sqlite.Dialector)
	if !ok || dialect != p.provenance.dialect || frame.Dialector != dialect || dialect.DriverName != p.provenance.driverName || dialect.DSN != p.provenance.dsn || dialect.Conn != p.provenance.dialectConn {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if p.provenance.n != nil {
		if err := p.nCheckFrame(frame); err != nil {
			return nil, err
		}
	}
	if p.provenance.kb != nil {
		if err := p.kbCheckFrame(frame); err != nil {
			return nil, err
		}
	}
	for _, config := range []*gorm.Config{frame.Config, p.provenance.root.Config} {
		if config.PrepareStmt || config.DryRun || config.QueryFields || p.provenance.kb == nil && p.provenance.n == nil && len(config.Plugins) != 0 {
			return nil, ErrNativeWikiNamespaceUnsupportedProfile
		}
	}
	if frame.Statement.SkipHooks || p.provenance.root.Statement.SkipHooks {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	return p, nil
}

func (o *nativeWikiNamespaceA0Owner) activate() error {
	if o == nil || !nativeA0IdentityValid(o.state, o.identity) {
		return ErrNativeWikiNamespaceExpired
	}
	if _, err := nativeA0Binding(o.frame); err != nil {
		return err
	}
	s := o.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Constructing || !s.inventory || s.tx == nil && !s.rootRead || s.poison != nil || s.ctx.Err() != nil {
		return ErrNativeWikiNamespaceExpired
	}
	s.phase = nativeA0Active
	return nil
}

func (s *nativeA0State) signal() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *nativeA0State) fence(commit bool, cause error) {
	s.mu.Lock()
	if !s.requested {
		s.requested = true
		s.commit = commit
		if commit && s.phase != nativeA0Active {
			s.commit = false
			s.poison = s.poisonJoin(23, ErrNativeWikiNamespaceExpired)
		}
		if s.current != nil || s.driverInFlight != 0 || s.namespaceUses != 0 {
			s.poison = s.poisonJoin(23, ErrNativeWikiNamespaceExpired)
			s.commit = false
		}
		if s.phase != nativeA0Closed && s.phase != nativeA0Quarantined {
			s.phase = nativeA0Closing
		}
		s.poison = s.poisonJoin(23, cause)
		close(s.release)
	}
	cancel := !s.commit || s.poison != nil
	s.mu.Unlock()
	if cancel {
		s.cancel()
	}
	s.signal()
}

func (o *nativeWikiNamespaceA0Owner) close(commit bool, cause error) error {
	if o == nil || o.state == nil {
		return ErrNativeWikiNamespaceExpired
	}
	s := o.state
	s.fence(commit, cause)
	s.mu.Lock()
	quarantined := s.quarantined
	prior := s.poison
	s.mu.Unlock()
	if quarantined {
		return errors.Join(prior, ErrNativeWikiNamespaceReleaseUnconfirmed)
	}
	timer := time.NewTimer(o.grace)
	defer timer.Stop()
	select {
	case <-s.done:
		s.mu.Lock()
		err := s.releaseErr
		s.mu.Unlock()
		return err
	case <-timer.C:
		s.mu.Lock()
		s.quarantined = true
		s.phase = nativeA0Quarantined
		s.poison = s.poisonJoin(24, ErrNativeWikiNamespaceReleaseUnconfirmed)
		err := s.poison
		s.mu.Unlock()
		s.cancel()
		return err
	}
}

func (s *nativeA0State) ownResources(root *sql.DB) {
	// The sole owner retains each short-Tx cancellation lexically. It is never
	// exposed through cleanup state or an operation/read callback.
	var shortLifetimeEnd context.CancelFunc
	if s.constructGate != nil {
		<-s.constructGate
	}
	s.mu.Lock()
	s.pendingAcquire = true
	s.mu.Unlock()
	conn, err := root.Conn(s.ctx)
	root = nil // cleanup below has no shared-root reference or operation callback
	s.mu.Lock()
	s.pendingAcquire = false
	s.conn = conn
	s.initErr = err
	closing := s.requested || s.ctx.Err() != nil
	s.mu.Unlock()
	if err == nil && !closing && !s.rootRead {
		// Lifetime is independent of the operation/query deadline. Only this
		// sole worker ends it, AFTER consumer termination and tx completion.
		s.mu.Lock()
		s.pendingBegin = true
		s.mu.Unlock()
		tx, beginErr := conn.BeginTx(s.lifetime, &sql.TxOptions{ReadOnly: true})
		s.mu.Lock()
		s.pendingBegin = false
		s.tx = tx
		s.initErr = beginErr
		s.mu.Unlock()
		err = beginErr
	}
	if err == nil && !closing && s.d1 != nil {
		err = s.checkD1Profile()
		s.mu.Lock()
		s.initErr = err
		s.mu.Unlock()
	}
	if err != nil || closing {
		s.fence(false, errors.Join(err, s.ctx.Err()))
	}
	close(s.ready)
	waiting := true
	for waiting {
		select {
		case request := <-s.d1Requests:
			request.result <- s.ownD1ShortTx(request, &shortLifetimeEnd)
		case <-s.release:
			waiting = false
		case <-s.ctx.Done():
			s.fence(false, s.ctx.Err())
			waiting = false
		}
	}
	for {
		s.mu.Lock()
		c := s.current
		if s.rootRead && c != nil && c.finishing && c.endAcknowledged {
			c.endAbandoned = true
			c.finished = true
			c.finishing = false
			c.err = errors.Join(c.err, c.endCause, s.poison, s.ctx.Err(), ErrNativeWikiNamespaceExpired)
			s.poison = s.poisonJoin(25, c.err)
			s.current = nil
			s.mu.Unlock()
			s.signal()
			continue
		}
		abandoned := s.rootRead && c != nil && c.finishing && c.endPending && c.endAbandoned && !s.pendingBegin
		drained := s.current == nil && s.driverInFlight == 0 && s.namespaceUses == 0 && (!s.rootRead || !s.rootBusy && !s.pendingBegin)
		changed := s.changed
		s.mu.Unlock()
		if abandoned {
			_ = s.ownD1ShortTx(&nativeD1TxRequest{call: c, result: make(chan error, 1)}, &shortLifetimeEnd)
			continue
		}
		if drained {
			break
		}
		// Fencing does not disable the sole owner's fixed end receiver.
		select {
		case request := <-s.d1Requests:
			request.result <- s.ownD1ShortTx(request, &shortLifetimeEnd)
		case <-changed:
		}
	}
	s.mu.Lock()
	commit := s.commit && s.poison == nil && !s.quarantined && s.ctx.Err() == nil
	tx := s.tx
	conn = s.conn
	s.mu.Unlock()
	var completion error
	if tx != nil {
		if commit {
			completion = tx.Commit()
			if completion != nil {
				completion = errors.Join(completion, tx.Rollback())
			}
		} else {
			completion = tx.Rollback()
		}
	}
	if conn != nil {
		completion = errors.Join(completion, conn.Close())
	}
	if shortLifetimeEnd != nil {
		shortLifetimeEnd()
	}
	s.endLifetime()
	completion = errors.Join(completion, s.deny.Close(), s.denyNil.Close())
	s.mu.Lock()
	s.releaseErr = errors.Join(s.poison, s.initErr, completion, s.ctx.Err())
	s.tx = nil
	s.conn = nil
	s.rootBusy = false
	if !s.quarantined {
		s.phase = nativeA0Closed
	}
	if s.d1 != nil {
		// Publish an immutable end-of-lease snapshot only after every ledger
		// write of this sole owner has finished (still under s.mu).
		snap := s.d1.snapshotLockedByState()
		s.d1.publishSnapshot(snap)
	}
	s.mu.Unlock()
	s.cancel()
	close(s.done)
}

// A whole synchronous native method/scan/hook/service-completion lease. Its
// fields are private; ReadContext is ephemeral fixed-call plumbing only.
type NativeWikiNamespaceA0Call struct {
	admitting, admissionFailed                bool
	endPending, endAcknowledged, endAbandoned bool
	endCause                                  error
	n                                         *nativeDefaultNamespaceCall
	kb                                        *nativeKBCall
	identity                                  *nativeA0Identity
	state                                     *nativeA0State
	role                                      NativeWikiNamespaceA0Role
	ctx                                       context.Context
	cancel                                    context.CancelFunc
	queries                                   int
	rows                                      []*sql.Rows
	finishing, finished                       bool
	err                                       error
}

func BeginNativeWikiNamespaceA0FacadeRead(frame *gorm.DB, ctx context.Context, role NativeWikiNamespaceA0Role) (*NativeWikiNamespaceA0Call, error) {
	if ctx == nil {
		return nil, ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := nativeA0Binding(frame)
	if err != nil {
		return nil, err
	}
	if (p.provenance.kb != nil || p.provenance.n != nil) || role < NativeWikiNamespaceA0Users || role > NativeWikiNamespaceA0Tenants || ctx != p.state.ctx {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Active || s.poison != nil {
		return nil, errors.Join(ErrNativeWikiNamespaceExpired, s.poison)
	}
	if s.current != nil {
		s.poison = s.poisonJoin(26, ErrNativeWikiNamespaceBusy)
		return nil, ErrNativeWikiNamespaceBusy
	}
	c := &NativeWikiNamespaceA0Call{identity: s.identity, state: s, role: role}
	child, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	s.current = c
	return c, nil
}

func (c *NativeWikiNamespaceA0Call) ReadContext() context.Context {
	if c == nil {
		return nil
	}
	return c.ctx
}

func CheckNativeWikiNamespaceA0RepositoryRead(frame *gorm.DB, ctx context.Context, role NativeWikiNamespaceA0Role, originalRoot *gorm.DB) error {
	if ctx == nil {
		return ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := nativeA0Binding(frame)
	if err != nil {
		return err
	}
	root, err := nativeA0Root(originalRoot)
	if err != nil {
		return err
	}
	if root != p.provenance.rootPool {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	c, ok := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if !ok || c == nil || c.ctx != ctx || c.state != p.state || c.role != role ||
		!nativeA0IdentityValid(p.state, c.identity) || ctx.Value(nativeA0FrameKey{}) != p.state.identity {
		return ErrNativeWikiNamespaceExpired
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Active || s.current != c || c.finishing || c.finished || s.poison != nil {
		return errors.Join(ErrNativeWikiNamespaceExpired, s.poison)
	}
	return nil
}

// Finish closes the admitted native read and preserves its terminal read error.
func (c *NativeWikiNamespaceA0Call) Finish(readErr error) (resultErr error) {
	// Cover every native facade, including row/cleanup errors first surfaced
	// here. Missing driver provenance must never become a later facade time.
	defer func() { resultErr = RequireStreamProofReadObservation(resultErr) }()
	if c == nil || c.state == nil {
		return errors.Join(readErr, ErrNativeWikiNamespaceExpired)
	}
	s := c.state
	s.mu.Lock()
	if c.n != nil && !c.n.returned && !c.admissionFailed {
		s.poison = s.poisonJoin(27, ErrNativeWikiNamespaceUnsupportedTerminal)
		s.mu.Unlock()
		return errors.Join(readErr, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	if c.finished {
		err := c.err
		s.mu.Unlock()
		return err
	}
	if c.finishing {
		s.mu.Unlock()
		return errors.Join(readErr, ErrNativeWikiNamespaceBusy)
	}
	c.finishing = true
	if s.current != c {
		s.mu.Unlock()
		return errors.Join(readErr, ErrNativeWikiNamespaceExpired)
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		drained := s.driverInFlight == 0
		changed := s.changed
		s.mu.Unlock()
		if drained {
			break
		}
		<-changed
	}
	// Native consumer has RETURNED or PANICKED before Finish. Only this path
	// may backstop-close registered rows; concurrent owner Close only cancels.
	for _, rows := range c.rows {
		readErr = errors.Join(readErr, rows.Close(), rows.Err())
	}
	s.mu.Lock()
	if s.phase != nativeA0Active || s.ctx.Err() != nil {
		readErr = errors.Join(readErr, ErrNativeWikiNamespaceExpired, s.ctx.Err())
	}
	readErr = errors.Join(readErr, s.poison)
	if c.n != nil {
		if c.role < NativeWikiNamespaceKBs && c.n.read != nil {
			c.n.read.done = true
		}
		readErr = errors.Join(readErr, c.n.finishError(readErr))
		// Native consumers have returned or panicked and owned Rows are drained.
		// Pending issuance remains a finish error, then every enabled view token
		// is invalidated before the current call can settle or be reused.
		c.n.enabledD1Issue = nil
		c.n.enabledReleased = nil
		c.n.enabledCompletion = nil
		c.n.enabledD1Scan = nil
		c.n.enabledD1AfterQuery = nil
		if c.n.enabledLoad != nil {
			c.n.enabledLoad.snapshot = nil
			c.n.enabledLoad.config = nil
			c.n.enabledLoad.account = nil
			c.n.enabledLoad.accountConfig = nil
			c.n.enabledLoad.key = nil
			c.n.enabledLoad.keyConfig = nil
		}
		for _, terminal := range c.n.d1 {
			terminal.enabled = nil
		}
	}
	if readErr == nil && c.kb != nil && (!c.kb.exited || c.kb.transition || c.kb.current != nil) {
		readErr = ErrNativeWikiNamespaceUnsupportedTerminal
	}
	c.err = readErr
	s.poison = s.poisonJoin(27, readErr)
	if s.rootRead {
		c.endPending = true
		s.mu.Unlock()
		s.signal()
		readErr = errors.Join(readErr, s.endD1Call(c))
		s.mu.Lock()
		readErr = errors.Join(readErr, c.err, s.poison, s.ctx.Err(), c.ctx.Err())
		if s.phase != nativeA0Active {
			readErr = errors.Join(readErr, ErrNativeWikiNamespaceExpired)
		}
		if c.endAcknowledged {
			readErr = errors.Join(readErr, c.endCause)
			if s.current == c {
				s.current = nil
			} else if !c.finished {
				readErr = errors.Join(readErr, ErrNativeWikiNamespaceUnsupportedTerminal)
			}
			c.finished = true
			c.finishing = false
		} else {
			// The owner keeps this exact call/Tx barrier until late completion.
			c.endAbandoned = true
			readErr = errors.Join(readErr, ErrNativeWikiNamespaceReleaseUnconfirmed)
		}
		c.err = readErr
		s.poison = s.poisonJoin(27, readErr)
		s.mu.Unlock()
	} else {
		c.finished = true
		s.current = nil
		s.mu.Unlock()
	}
	c.cancel()
	s.signal()
	return readErr
}

func (p *nativeA0Pool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		return nil, ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, ok := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if p == nil || p.state == nil || !ok || c == nil || c.state != p.state || ctx != c.ctx ||
		!nativeA0IdentityValid(p.state, c.identity) || ctx.Value(nativeA0FrameKey{}) != p.state.identity {
		return nil, ErrNativeWikiNamespaceExpired
	}
	if p.provenance == nil || !nativeA0IdentityValid(p.state, p.provenance.identity) || p.provenance.rootConfig == nil || p.provenance.frameConfig == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	root, err := nativeA0Root(p.provenance.root)
	if err != nil {
		return nil, err
	}
	if root != p.provenance.rootPool || p.provenance.root.Config != p.provenance.rootConfig || p.provenance.frameConfig.ConnPool != p {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if p.provenance.n != nil {
		if err := p.nCheckContext(ctx); err != nil {
			return nil, err
		}
	}
	if p.provenance.kb != nil {
		if err := p.kbCheckRootAndContext(ctx); err != nil {
			return nil, err
		}
	}
	s := p.state
	s.mu.Lock()
	if s.phase != nativeA0Active || s.current != c || c.finishing || c.finished || s.poison != nil {
		err := errors.Join(ErrNativeWikiNamespaceExpired, s.poison)
		s.mu.Unlock()
		return nil, err
	}
	if s.tx == nil {
		s.poison = s.poisonJoin(28, ErrNativeWikiNamespaceUnsupportedProfile)
		s.mu.Unlock()
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	queryCap, rowCap := maxQueriesPerCall, maxRegisteredRowsPerCall
	if c.n != nil {
		queryCap, rowCap = c.n.queryCap, c.n.queryCap
		if p.provenance.n.d1 != nil {
			queryCap, rowCap = 3*queryCap+2, 3*rowCap+2
		}
		if c.n.enabledReleased != nil {
			tok := types.NativeEnabledReleasedTokenOf(c.ctx)
			if c.n.released >= types.NativeWikiNamespaceD1ReleasedAlive && c.n.released <= types.NativeWikiNamespaceD1ReleasedDenied {
				if !types.CheckNativeEnabledReleasedScalar(tok, c.n.released, c.n.id, c.n.kb, query, args) {
					err := ErrNativeWikiNamespaceUnsupportedTerminal
					s.poison = s.poisonJoin(62, err)
					s.mu.Unlock()
					return nil, err
				}
			} else if c.n.read != nil {
				switch c.n.read.kind {
				case types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNRevocationSQL, types.NativeWikiNamespaceNLocalSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNDeniedSQL:
					if !types.CheckNativeEnabledReleasedReadSQL(c.ctx, p.provenance.root, tok, c.n.read.kind, c.n.id, c.n.kb, query, args) {
						err := ErrNativeWikiNamespaceUnsupportedTerminal
						s.poison = s.poisonJoin(62, err)
						s.mu.Unlock()
						return nil, err
					}
				}
			}
		}
		if err := p.d1AdmitQueryLocked(c); err != nil {
			s.poison = s.poisonJoin(28, err)
			s.mu.Unlock()
			return nil, err
		}
	} else if c.role == NativeWikiNamespaceKBs {
		queryCap, rowCap = 9, 9
		if err := p.kbAdmitQueryLocked(c); err != nil {
			s.poison = s.poisonJoin(28, err)
			s.mu.Unlock()
			return nil, err
		}
	}
	if c.queries >= queryCap || len(c.rows) >= rowCap || s.driverInFlight != 0 {
		s.poison = s.poisonJoin(28, ErrNativeWikiNamespaceUnsupportedTerminal)
		s.mu.Unlock()
		return nil, ErrNativeWikiNamespaceUnsupportedTerminal
	}
	c.queries++
	s.driverInFlight++
	tx := s.tx
	if s.d1 != nil {
		s.d1.actualDriverQueries++
	}
	s.mu.Unlock()
	rows, err := tx.QueryContext(ctx, query, args...)
	// Observe the actual driver failure before GORM/service diagnostics and
	// native cleanup can delay its return. Later mixed failures remain intact.
	err = ObserveStreamProofReadErrorContext(ctx, err)
	s.mu.Lock()
	active := s.phase == nativeA0Active && s.current == c && !c.finishing && ctx.Err() == nil && s.poison == nil
	valid := err == nil && rows != nil && active
	if valid {
		if s.d1 != nil {
			s.d1.registeredRows++
		}
		c.rows = append(c.rows, rows)
		if c.n != nil {
			if p.provenance.n.d1 != nil && len(c.n.d1) > 0 && c.n.d1[len(c.n.d1)-1].headerOpen {
				c.n.d1[len(c.n.d1)-1].headerRows = rows
			} else {
				c.n.read.rows = rows
			}
		}
		if c.kb != nil {
			c.kb.current.rows = rows
		}
		s.driverInFlight--
		s.mu.Unlock()
		s.signal()
		return rows, nil
	}
	s.mu.Unlock()
	if rows != nil {
		err = errors.Join(err, rows.Close(), rows.Err())
	}
	err = errors.Join(err, ctx.Err())
	if !active {
		err = errors.Join(err, ErrNativeWikiNamespaceExpired)
	}
	if err == nil {
		err = ErrNativeWikiNamespaceUnsupportedTerminal
	}
	s.mu.Lock()
	s.driverInFlight--
	s.poison = s.poisonJoin(28, err)
	s.mu.Unlock()
	s.signal()
	return nil, err
}

func nativeA0TerminalError(ctx context.Context) error {
	if ctx == nil {
		return ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrNativeWikiNamespaceUnsupportedTerminal
}

func (p *nativeA0Pool) ExecContext(ctx context.Context, _ string, _ ...any) (sql.Result, error) {
	err := nativeA0TerminalError(ctx)
	p.poisonTerminal(err)
	return nil, err
}

func (p *nativeA0Pool) PrepareContext(ctx context.Context, _ string) (*sql.Stmt, error) {
	err := nativeA0TerminalError(ctx)
	p.poisonTerminal(err)
	return nil, err
}

func (p *nativeA0Pool) QueryRowContext(ctx context.Context, _ string, _ ...any) *sql.Row {
	err := nativeA0TerminalError(ctx)
	if p == nil || p.state == nil || p.state.deniedRow == nil {
		return nativeA0DeniedErrorRow(err)
	}
	if ctx == nil {
		p.poisonTerminal(ErrNativeWikiNamespaceNilContext)
		return p.state.nilRow
	}
	p.poisonTerminal(err)
	if err == context.Canceled {
		return p.state.canceledRow
	}
	if err == context.DeadlineExceeded {
		return p.state.deadlineRow
	}
	if err != ErrNativeWikiNamespaceUnsupportedTerminal {
		return nativeA0DeniedErrorRow(err)
	}
	return p.state.deniedRow
}

func nativeA0DeniedErrorRow(err error) *sql.Row {
	// Defensive malformed-handle/custom-context path, still genuine sql.Row.
	// Connect can never succeed, so Close leaves no live connection/consumer.
	denied := sql.OpenDB(nativeA0DeniedConnector{err})
	row := denied.QueryRowContext(context.Background(), "denied")
	_ = denied.Close()
	return row
}

func (s *nativeA0State) initDenials() {
	s.deny = sql.OpenDB(nativeA0DeniedConnector{ErrNativeWikiNamespaceUnsupportedTerminal})
	s.denyNil = sql.OpenDB(nativeA0DeniedConnector{ErrNativeWikiNamespaceNilContext})
	// Genuine error Rows contain no consumer/connection. They are immutable
	// on Err/Scan and preserve terminal sentinels even after cleanup closes the
	// isolated DBs. No fabricated sql.Row or original-driver invocation exists.
	s.deniedRow = s.deny.QueryRowContext(context.Background(), "denied")
	s.nilRow = s.denyNil.QueryRowContext(context.Background(), "denied")
	canceled, stop := context.WithCancel(context.Background())
	stop()
	s.canceledRow = s.deny.QueryRowContext(canceled, "denied")
	deadline, stopDeadline := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer stopDeadline()
	s.deadlineRow = s.deny.QueryRowContext(deadline, "denied")
}

func (p *nativeA0Pool) poisonTerminal(err error) {
	if p == nil || p.state == nil {
		return
	}
	p.state.mu.Lock()
	if p.state.phase == nativeA0Active {
		p.state.poison = p.state.poisonJoin(29, err)
	}
	p.state.mu.Unlock()
}

type nativeA0DeniedConnector struct{ err error }

func (d nativeA0DeniedConnector) Connect(context.Context) (driver.Conn, error) { return nil, d.err }
func (d nativeA0DeniedConnector) Driver() driver.Driver                        { return nativeA0DeniedDriver{d.err} }

type nativeA0DeniedDriver struct{ err error }

func (d nativeA0DeniedDriver) Open(string) (driver.Conn, error) { return nil, d.err }

var _ gorm.ConnPool = (*nativeA0Pool)(nil)
