package access

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Separate K1 profile; A0's plugin-free profile and cap-one roles stay intact.
// No production constructor caller, namespace/source scope or executor ticket.
type nativeKBProfile struct {
	inventory *types.NativeWikiKBGuardInventory
	service   any
}
type nativeKBStep struct {
	kind      types.NativeWikiKBReadStep
	sequence  int
	attempted bool
	rows      *sql.Rows
}
type nativeKBCall struct {
	id                          string
	buffer                      *types.KnowledgeBase
	next                        int
	current                     *nativeKBStep
	transition, entered, exited bool
}

var nativeKBGrammar = [...]types.NativeWikiKBReadStep{
	0, types.NativeWikiKBPrivateOwner, types.NativeWikiKBEvaluation,
	types.NativeWikiKBPrivateOwner, types.NativeWikiKBEvaluation,
	types.NativeWikiKBPrivateOwner, types.NativeWikiKBManaged,
	types.NativeWikiKBTenant, types.NativeWikiKBDenied,
}

func newNativeWikiNamespaceKB(root *gorm.DB, ctx context.Context, service any) (*nativeWikiNamespaceA0Owner, WebKnowledgeLookup, error) {
	return newNativeWikiNamespaceKBLimits(root, ctx, service, nativeA0OperationLimit, nativeA0CleanupGrace)
}

func newNativeWikiNamespaceKBLimits(root *gorm.DB, ctx context.Context, service any, operation, grace time.Duration) (*nativeWikiNamespaceA0Owner, WebKnowledgeLookup, error) {
	if ctx == nil {
		return nil, nil, ErrNativeWikiNamespaceNilContext
	}
	if err := types.CheckNativeWikiKBPlainContext(ctx); err != nil {
		return nil, nil, err
	}
	if operation <= 0 || grace <= 0 {
		return nil, nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	pool, err := nativeA0Root(root)
	if err != nil {
		return nil, nil, err
	}
	dialect, ok := root.Dialector.(*sqlite.Dialector)
	if !ok || dialect == nil || root.Statement.Context != context.Background() ||
		(dialect.DriverName != "" && dialect.DriverName != "sqlite3") || dialect.Conn != nil && dialect.Conn != pool || !nativeA0NominalService(service, NativeWikiNamespaceKBs) {
		return nil, nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	checker, ok := service.(interface{ CheckNativeWikiNamespaceKBRoot(*gorm.DB) error })
	if !ok {
		return nil, nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := checker.CheckNativeWikiNamespaceKBRoot(root); err != nil {
		return nil, nil, err
	}
	inventory, err := types.CaptureNativeWikiKBGuardInventory(root)
	if err != nil {
		return nil, nil, err
	}
	if err := inventory.Check(root, true); err != nil {
		return nil, nil, err
	}
	op, cancel := context.WithTimeout(ctx, operation)
	enrolled, err := types.EnrollNativeWikiKBContext(op, inventory)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	lifetime, end := context.WithCancel(context.Background())
	s := &nativeA0State{phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel, lifetime: lifetime, endLifetime: end, ready: make(chan struct{}), release: make(chan struct{}), changed: make(chan struct{}), done: make(chan struct{})}
	s.identity = &nativeA0Identity{s, s.token, 1}
	s.ctx = context.WithValue(enrolled, nativeA0FrameKey{}, s.identity)
	s.initDenials()
	p := &nativeA0Provenance{protocol: types.NativeWikiNamespaceProtocolK1, identity: s.identity, root: root, rootPool: pool, rootConfig: root.Config, dialect: dialect, driverName: dialect.DriverName, dsn: dialect.DSN, dialectConn: dialect.Conn, kb: &nativeKBProfile{inventory, service}}
	o := &nativeWikiNamespaceA0Owner{identity: s.identity, state: s, provenance: p, grace: grace}
	go s.ownResources(pool)
	select {
	case <-s.ready:
		s.mu.Lock()
		cause, phase := s.initErr, s.phase
		s.mu.Unlock()
		if cause != nil || phase != nativeA0Constructing {
			return o, nil, errors.Join(cause, o.close(false, cause))
		}
	case <-op.Done():
		return o, nil, o.close(false, op.Err())
	}
	frame := root.Session(&gorm.Session{NewDB: true, Context: s.ctx, Initialized: true}).Session(&gorm.Session{})
	frame, err = types.AttachNativeWikiKBFrame(frame, inventory)
	if err != nil {
		return o, nil, o.close(false, err)
	}
	hidden := &nativeA0Pool{state: s, provenance: p}
	frame.Config.ConnPool, frame.Statement.ConnPool = hidden, hidden
	frame.Statement.DB = frame
	p.frameConfig = frame.Config
	o.frame = frame
	factory, ok := service.(interface {
		NativeWikiNamespaceKBs(*gorm.DB) (WebKnowledgeLookup, error)
	})
	if !ok {
		return o, nil, o.close(false, ErrNativeWikiNamespaceUnsupportedProfile)
	}
	read, err := factory.NativeWikiNamespaceKBs(frame)
	if err != nil {
		return o, nil, o.close(false, err)
	}
	s.mu.Lock()
	s.inventory = read != nil
	s.mu.Unlock()
	return o, read, nil
}

func (p *nativeA0Pool) kbCheckRootAndContext(ctx context.Context) error {
	if p == nil || p.provenance == nil || p.provenance.kb == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	k := p.provenance.kb
	if err := k.inventory.Check(p.provenance.root, true); err != nil {
		return err
	}
	return k.inventory.CheckEnrollment(p.provenance.frameConfig, ctx)
}

func (p *nativeA0Pool) kbCheckFrame(db *gorm.DB) error {
	if err := p.kbCheckRootAndContext(db.Statement.Context); err != nil {
		return err
	}
	if err := p.provenance.kb.inventory.CheckEnrollment(db.Config, db.Statement.Context); err != nil {
		return err
	}
	return p.provenance.kb.inventory.Check(db, false)
}

func CheckNativeWikiNamespaceKBService(frame *gorm.DB, service any, constructing bool) error {
	p, err := nativeA0Binding(frame)
	if err != nil {
		return err
	}
	if p.provenance.n != nil {
		return p.nPoison(types.ErrNativeWikiKBLifecycle)
	}
	if p.provenance.kb == nil || !nativeA0NominalService(service, NativeWikiNamespaceKBs) || p.provenance.kb.service != service {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	check, ok := service.(interface{ CheckNativeWikiNamespaceKBRoot(*gorm.DB) error })
	if !ok {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := check.CheckNativeWikiNamespaceKBRoot(p.provenance.root); err != nil {
		return err
	}
	p.state.mu.Lock()
	phase := p.state.phase
	p.state.mu.Unlock()
	if constructing && phase != nativeA0Constructing || !constructing && phase != nativeA0Active {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

func BeginNativeWikiNamespaceKBFacadeRead(frame *gorm.DB, ctx context.Context, service any, id string) (*NativeWikiNamespaceA0Call, error) {
	if ctx == nil {
		return nil, ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckNativeWikiNamespaceKBService(frame, service, false); err != nil {
		return nil, err
	}
	p, err := nativeA0Binding(frame)
	if err != nil {
		return nil, err
	}
	s := p.state
	if ctx != s.ctx {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Active || s.poison != nil {
		return nil, errors.Join(ErrNativeWikiNamespaceExpired, s.poison)
	}
	if s.current != nil {
		s.poison = errors.Join(s.poison, ErrNativeWikiNamespaceBusy)
		return nil, ErrNativeWikiNamespaceBusy
	}
	c := &NativeWikiNamespaceA0Call{identity: s.identity, state: s, role: NativeWikiNamespaceKBs, kb: &nativeKBCall{id: id, current: &nativeKBStep{sequence: 0}}}
	child, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	s.current = c
	return c, nil
}

func CheckNativeWikiNamespaceKBResult(frame *gorm.DB, ctx context.Context, kb *types.KnowledgeBase) error {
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
	c, ok := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if !ok || c == nil || c.ctx != ctx || c.state != p.state || !nativeA0IdentityValid(p.state, c.identity) {
		return ErrNativeWikiNamespaceExpired
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if p.state.poison != nil {
		return errors.Join(ErrNativeWikiNamespaceExpired, p.state.poison)
	}
	if p.state.phase != nativeA0Active || p.state.current != c || c.kb == nil || !c.kb.exited || c.kb.buffer != kb || kb == nil || kb.ID != c.kb.id || c.kb.current != nil || p.state.poison != nil {
		return p.kbPoisonLocked(ErrNativeWikiNamespaceExpired)
	}
	return nil
}

// Actual hook/Scan clones can lose Settings/Dest and copy Config for Logger.
// Validate only surviving exact pool/context/dialect and frozen inventory here;
// the HookEnter destination has a separate strict single-buffer check.
func (p *nativeA0Pool) kbSeam(db *gorm.DB) (call *NativeWikiNamespaceA0Call, err error) {
	if p != nil && p.provenance != nil && p.provenance.n != nil {
		return nil, p.nPoison(types.ErrNativeWikiKBLifecycle)
	}
	retainFailure := true
	defer func() {
		if err != nil && retainFailure {
			p.kbPoison(err)
		}
	}()
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.kb == nil || db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if db.Config.ConnPool != p || db.Statement.ConnPool != p || db.Dialector != p.provenance.dialect || db.Statement.SkipHooks {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := p.kbCheckFrame(db); err != nil {
		return nil, err
	}
	c, ok := db.Statement.Context.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if !ok || c == nil || c.ctx != db.Statement.Context || c.state != p.state || c.role != NativeWikiNamespaceKBs || c.kb == nil || !nativeA0IdentityValid(p.state, c.identity) || db.Statement.Context.Value(nativeA0FrameKey{}) != p.state.identity {
		return nil, ErrNativeWikiNamespaceExpired
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if p.state.poison != nil {
		retainFailure = false
	}
	if p.state.phase != nativeA0Active || p.state.current != c || c.finishing || c.finished || p.state.poison != nil {
		return nil, errors.Join(ErrNativeWikiNamespaceExpired, p.state.poison)
	}
	return c, nil
}

// Terminal protocol errors poison only this exact CURRENT ACTIVE K1 call.
// Ordinary/A0/malformed foreign state cannot acquire or lose authority here.
func (p *nativeA0Pool) kbPoisonLocked(err error) error {
	if err == nil || p == nil || p.state == nil || p.provenance == nil || p.provenance.kb == nil {
		return err
	}
	s := p.state
	c := s.current
	if s.phase == nativeA0Active && c != nil && c.state == s && c.role == NativeWikiNamespaceKBs && c.kb != nil && nativeA0IdentityValid(s, p.provenance.identity) {
		s.poison = errors.Join(s.poison, err)
	}
	return err
}

func (p *nativeA0Pool) kbPoison(err error) error {
	if p == nil || p.state == nil {
		return err
	}
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	return p.kbPoisonLocked(err)
}

func (p *nativeA0Pool) NativeWikiNamespaceKBPresence(db *gorm.DB) (bool, error) {
	if p != nil && p.provenance != nil && p.provenance.n != nil {
		return true, p.nPoison(types.ErrNativeWikiKBLifecycle)
	}

	if p == nil || p.provenance == nil {
		return false, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if p.provenance.kb == nil {
		return false, nil
	} // old A0 is not K1 enrollment
	_, err := p.kbSeam(db)
	return true, err
}

func (p *nativeA0Pool) kbAdmitQueryLocked(c *NativeWikiNamespaceA0Call) error {
	if p.provenance.kb == nil || c.kb == nil || c.kb.transition || c.kb.exited || c.kb.current == nil || c.kb.current.attempted || c.kb.current.rows != nil {
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	if c.kb.current.sequence != c.queries || c.queries >= len(nativeKBGrammar) || c.kb.current.kind != nativeKBGrammar[c.queries] {
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	c.kb.current.attempted = true
	return nil
}

func (p *nativeA0Pool) kbConsume(c *NativeWikiNamespaceA0Call, step *nativeKBStep, cause error) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.kb == nil {
		return errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	s := p.state
	s.mu.Lock()
	if c == nil || c.role != NativeWikiNamespaceKBs || c.kb == nil || step == nil || s.phase != nativeA0Active || c.state != s || s.current != c || !nativeA0IdentityValid(s, c.identity) || c.finishing || c.finished || c.kb.exited || c.kb.current != step || c.kb.transition || s.driverInFlight != 0 || s.poison != nil {
		err := p.kbPoisonLocked(errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal))
		err = errors.Join(err, s.poison)
		s.mu.Unlock()
		return err
	}
	registered := false
	for _, row := range c.rows {
		if row == step.rows && row != nil {
			registered = true
			break
		}
	}
	pair := step.attempted && registered && step.sequence == c.queries-1 && step.sequence >= 0 && step.sequence < len(nativeKBGrammar) && step.kind == nativeKBGrammar[step.sequence]
	if !pair {
		// A pre-driver refusal can end only in error, never consume/advance.
		if step.attempted || step.rows != nil || cause == nil {
			cause = errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal)
		}
		p.kbPoisonLocked(cause)
		s.mu.Unlock()
		return cause
	}
	c.kb.transition = true
	rows := step.rows
	s.mu.Unlock()
	if rows != nil {
		cause = errors.Join(cause, rows.Close(), rows.Err())
	} else if cause == nil {
		cause = ErrNativeWikiNamespaceUnsupportedTerminal
	}
	s.mu.Lock()
	if s.phase != nativeA0Active || s.ctx.Err() != nil || s.current != c || c.kb.current != step || c.finishing || c.finished {
		cause = errors.Join(cause, ErrNativeWikiNamespaceExpired, s.ctx.Err())
	}
	c.kb.transition = false
	if cause == nil && s.poison == nil {
		c.kb.current = nil
		c.kb.next = step.sequence + 1
	} else {
		p.kbPoisonLocked(cause)
		cause = s.poison
	}
	s.mu.Unlock()
	return cause
}

func (p *nativeA0Pool) NativeWikiNamespaceKBHookEnter(db *gorm.DB, row *types.KnowledgeBase) error {
	c, err := p.kbSeam(db)
	if err != nil {
		return err
	}
	v := db.Statement.ReflectValue
	if row == nil || row.ID != c.kb.id || db.Statement.Dest != row || db.Statement.CurDestIndex != 0 || v.Kind() != reflect.Struct || !v.CanAddr() || v.Addr().Interface() != row {
		return p.kbPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	p.state.mu.Lock()
	step := c.kb.current
	valid := !c.kb.entered && !c.kb.exited && step != nil && step.sequence == 0 && step.attempted && step.rows != nil && c.queries == 1
	if !valid {
		err := p.kbPoisonLocked(ErrNativeWikiNamespaceUnsupportedTerminal)
		p.state.mu.Unlock()
		return err
	}
	p.state.mu.Unlock()
	if err := p.kbConsume(c, step, nil); err != nil {
		return err
	}
	p.state.mu.Lock()
	c.kb.entered = true
	c.kb.buffer = row
	p.state.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceKBStepBegin(db *gorm.DB, kb string, kind types.NativeWikiKBReadStep) error {
	c, err := p.kbSeam(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	k := c.kb
	if s.phase != nativeA0Active || s.current != c || s.poison != nil || c.finishing || c.finished || !k.entered || k.exited || k.transition || k.id != kb || k.current != nil || s.driverInFlight != 0 || k.next >= len(nativeKBGrammar) || kind != nativeKBGrammar[k.next] {
		s.poison = errors.Join(s.poison, ErrNativeWikiNamespaceUnsupportedTerminal)
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	k.current = &nativeKBStep{kind: kind, sequence: k.next}
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceKBStepEnd(db *gorm.DB, kb string, kind types.NativeWikiKBReadStep, readErr error) error {
	c, err := p.kbSeam(db)
	if err != nil {
		return errors.Join(readErr, err)
	}
	p.state.mu.Lock()
	step := c.kb.current
	valid := p.state.phase == nativeA0Active && p.state.current == c && p.state.poison == nil && !c.finishing && !c.finished && c.kb.entered && !c.kb.exited && c.kb.id == kb && step != nil && step.kind == kind
	if !valid {
		err := p.kbPoisonLocked(errors.Join(readErr, ErrNativeWikiNamespaceUnsupportedTerminal))
		p.state.mu.Unlock()
		return err
	}
	p.state.mu.Unlock()
	return p.kbConsume(c, step, readErr)
}

func (p *nativeA0Pool) NativeWikiNamespaceKBHookExit(db *gorm.DB, row *types.KnowledgeBase, hookErr error) error {
	c, err := p.kbSeam(db)
	if err != nil {
		return errors.Join(hookErr, err)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	k := c.kb
	valid := k.entered && !k.exited && !k.transition && k.current == nil && k.buffer == row
	if !valid || hookErr == nil && (k.next < 7 || k.next > 9) {
		hookErr = errors.Join(hookErr, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	k.exited = true
	s.poison = errors.Join(s.poison, hookErr)
	return hookErr
}
