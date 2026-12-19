package access

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type nativeDefaultNamespaceProfile struct {
	enabled   *nativeEnabledDocumentOperation
	d1        *nativeD1NamespaceParent
	inventory *types.NativeWikiKBGuardInventory
	services  [5]any
	identity  types.WikiReadGrantIdentity
	original  context.Context
	check     *nativeDefaultNamespaceOperation
}
type nativeEnabledReleasedView struct {
	db  *gorm.DB
	cfg *gorm.Config
	ctx context.Context
}

type nativeEnabledReleasedCall struct {
	active         bool
	token          *types.NativeEnabledReleasedToken
	kind           types.NativeWikiNamespaceD1Released
	id, kb         string
	releasedConfig *gorm.Config
	releasedDB     *gorm.DB
	releasedStmt   *gorm.Statement
	view           *gorm.DB
	parent         *gorm.DB
	config         *gorm.Config
	statement      *gorm.Statement
	ctx            context.Context
	slot           uint8
	generation     uint64
	rootCausal     bool
	topLevel       bool
	pendingNested  *releasedGuardExecution
	entered        bool
	exited         bool
	views          [16]nativeEnabledReleasedView
	viewCount      uint8
}

type nativeEnabledKBFlagsState struct {
	set                     bool
	clocks, documents, entries bool
}
type nativeEnabledClockRecordState struct {
	set, consumed                          bool
	record                                 types.NativeEnabledD1KBClockRecord
	fenced                                 bool
	ordinal                                uint64
	header                                 types.NativeWikiNamespaceD1Header
}
type nativeDefaultNamespaceRead struct {
	depth                      int
	kind                       types.NativeWikiNamespaceNSQL
	attempted, consuming, done bool
	rows                       *sql.Rows
}
type (
	nativeDefaultNamespaceBusiness struct {
		sqls         uint8
		fact         bool
		children     [12]uint8
		observations [9]uint8
		kind         types.NativeWikiNamespaceNBusiness
		id, kb       string
	}
	nativeDefaultNamespaceRecord struct {
		kind    types.NativeWikiNamespaceNObservation
		binding types.NativeWikiNamespaceNBinding
	}
	nativeDefaultNamespaceCall struct {
		enabledIdentity                            *nativeEnabledIdentityConsumer
		enabledLoad                                *nativeEnabledLoadCall
		enabledStep                                *nativeEnabledStepState
		enabledCompletion                          *nativeEnabledCompletionView
		enabledD1Scan                              *nativeEnabledD1ScanState
		enabledD1AfterQuery                        *nativeEnabledD1AfterQueryState
		enabledD1Issue                             *nativeEnabledD1IssuedTerminal
		enabledReleased                            *nativeEnabledReleasedCall
		enabledKBFlags                             nativeEnabledKBFlagsState
		enabledClockRecords                        [2]nativeEnabledClockRecordState
		released                                   types.NativeWikiNamespaceD1Released
		releasedConfig                             *gorm.Config
		releasedDB                                 *gorm.DB
		d1                                         []*nativeD1TerminalState
		docStamp                                   string
		handoffVerified                            bool
		handoff                                    types.NativeWikiNamespaceNBinding
		ownerSeen, ownerStamped                    bool
		sourcePersonal, sourceExact, sourceManaged bool
		hookChildren                               [12]uint8
		owner                                      string
		tenant                                     uint64
		id, kb                                     string
		buffer                                     any
		queryCap                                   int
		sequence                                   []types.NativeWikiNamespaceNSQL
		index                                      int
		read                                       *nativeDefaultNamespaceRead
		stack                                      []nativeDefaultNamespaceBusiness
		records                                    []nativeDefaultNamespaceRecord
		helpers, events                            int
		entered, exited, returned                  bool
		causes                                     []error
		bindings                                   map[types.NativeWikiNamespaceNObservation]map[string]types.NativeWikiNamespaceNBinding
	}
)

func (n *nativeDefaultNamespaceCall) finishError(cause error) error {
	result := errors.Join(n.causes...)
	if n.enabledD1Issue != nil || n.enabledCompletion != nil || n.enabledStep != nil || n.enabledD1Scan != nil || n.enabledD1AfterQuery != nil || cause == nil && n.enabledLoad != nil && n.enabledLoad.index != len(n.enabledLoad.sequence) {
		result = errors.Join(result, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	if len(n.d1) != 0 {
		result = errors.Join(result, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	if cause == nil && (!n.exited && n.buffer != nil || len(n.stack) != 0 || len(n.records) != 0 || n.read != nil && !n.read.done) {
		result = errors.Join(result, ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	return result
}

func (p *nativeA0Pool) nPoison(cause error) error {
	if cause == nil {
		return nil
	}
	if p == nil || p.state == nil || p.provenance == nil {
		return cause
	}
	if p.provenance.protocol == types.NativeWikiNamespaceProtocolK1 && p.provenance.kb != nil && p.provenance.n == nil {
		return p.kbPoison(cause)
	}
	s := p.state
	s.mu.Lock()
	if s.phase == nativeA0Active && s.current != nil && s.current.state == s && nativeA0IdentityValid(s, p.provenance.identity) {
		s.poison = s.poisonJoin(42, cause)
	}
	s.mu.Unlock()
	return cause
}

func (p *nativeA0Pool) nCheckContext(ctx context.Context) error {
	if p == nil || p.provenance == nil || p.provenance.n == nil || ctx == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	n := p.provenance.n
	raw, err := nativeA0Root(p.provenance.root)
	if err != nil {
		return err
	}
	if raw != p.provenance.rootPool || p.provenance.root.Config != p.provenance.rootConfig || p.provenance.frameConfig == nil || p.provenance.frameConfig.ConnPool != p {
		return ErrForbidden
	}
	dialect := p.provenance.dialect
	if dialect == nil || p.provenance.root.Dialector != dialect || dialect.DriverName != p.provenance.driverName || dialect.DSN != p.provenance.dsn || dialect.Conn != p.provenance.dialectConn {
		return ErrForbidden
	}

	if err := n.inventory.Check(p.provenance.root, true); err != nil {
		return err
	}
	config := p.provenance.frameConfig
	if c, _ := ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call); c != nil && c.state == p.state && c.ctx == ctx && c.n != nil && c.n.released != 0 {
		config = c.n.releasedConfig
	}
	db := &gorm.DB{Config: config, Statement: &gorm.Statement{Context: ctx, ConnPool: p}}
	if err := types.CheckNativeWikiNamespaceNEnrollment(db, n.inventory); err != nil {
		return err
	}
	if n.enabled != nil {
		return n.enabled.checkBinding(p, ctx)
	}
	if n.d1 != nil {
		owner := n.d1.currentOwner()
		if owner == nil || owner.state != p.state || p.state.d1 != n.d1 || p.state.rootRead != (n.d1.phase != types.NativeWikiNamespaceD1PhaseFrame) {
			return types.ErrNativeWikiNamespaceD1
		}
		if err := types.CheckNativeWikiNamespaceD1Phase(db, n.d1.phase); err != nil {
			return err
		}
	}
	identity, err := WikiReadIdentity(ctx)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(identity, n.identity) {
		return ErrForbidden
	}
	return n.check.checkBinding(ctx)
}

func (p *nativeA0Pool) nCheckFrame(db *gorm.DB) error {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.ConnPool != p || db.ConnPool != p || p == nil || p.provenance == nil || db.Dialector != p.provenance.dialect {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := p.nCheckContext(db.Statement.Context); err != nil {
		return err
	}
	return types.CheckNativeWikiNamespaceNEnrollment(db, p.provenance.n.inventory)
}

func (p *nativeA0Pool) nCall(db *gorm.DB) (*NativeWikiNamespaceA0Call, error) {
	if err := p.nCheckFrame(db); err != nil {
		return nil, p.nPoison(err)
	}
	c, ok := db.Statement.Context.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
	if !ok || c == nil || c.n == nil || c.state != p.state || c.ctx != db.Statement.Context || !nativeA0IdentityValid(p.state, c.identity) {
		return nil, p.nPoison(ErrNativeWikiNamespaceExpired)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Active || s.current != c || s.tx == nil || c.finished || c.finishing || s.poison != nil {
		return nil, errors.Join(ErrNativeWikiNamespaceExpired, s.poison)
	}
	return c, nil
}

func (p *nativeA0Pool) NativeWikiNamespaceProtocol(db *gorm.DB) (types.NativeWikiNamespaceProtocol, error) {
	if p == nil || p.state == nil || p.provenance == nil || !nativeA0IdentityValid(p.state, p.provenance.identity) {
		return 0, ErrNativeWikiNamespaceExpired
	}
	pr := p.provenance
	switch pr.protocol {
	case types.NativeWikiNamespaceProtocolA0:
		if pr.kb != nil || pr.n != nil {
			return 0, ErrNativeWikiNamespaceUnsupportedProfile
		}
		if db == nil || db.Config == nil || db.Statement == nil || db.ConnPool != p || db.Statement.ConnPool != p {
			return 0, ErrNativeWikiNamespaceUnsupportedProfile
		}
		view := &gorm.DB{Config: pr.frameConfig}
		view.Statement = &gorm.Statement{DB: view, Context: p.state.ctx, ConnPool: p}
		if _, err := nativeA0Binding(view); err != nil {
			return 0, err
		}
		for index, service := range pr.services {
			if !nativeA0NominalService(service, NativeWikiNamespaceA0Role(index+1)) {
				return 0, ErrNativeWikiNamespaceUnsupportedProfile
			}
		}
		c, ok := db.Statement.Context.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
		if !ok || c == nil || c.n != nil || c.kb != nil || c.state != p.state || c.ctx != db.Statement.Context || !nativeA0IdentityValid(p.state, c.identity) {
			return 0, ErrNativeWikiNamespaceExpired
		}
		p.state.mu.Lock()
		valid := p.state.phase == nativeA0Active && p.state.current == c && !c.finished && !c.finishing && p.state.poison == nil
		p.state.mu.Unlock()
		if !valid {
			return 0, ErrNativeWikiNamespaceExpired
		}
	case types.NativeWikiNamespaceProtocolK1:
		if pr.kb == nil || pr.n != nil {
			return 0, ErrNativeWikiNamespaceUnsupportedProfile
		}
		if _, err := p.kbSeam(db); err != nil {
			return 0, err
		}
	case types.NativeWikiNamespaceProtocolN:
		if pr.n == nil || pr.kb != nil {
			return 0, p.nPoison(ErrNativeWikiNamespaceUnsupportedProfile)
		}
		if _, err := p.nCall(db); err != nil {
			return 0, err
		}
	default:
		return 0, p.nPoison(ErrNativeWikiNamespaceUnsupportedProfile)
	}
	return pr.protocol, nil
}

func (p *nativeA0Pool) nAdmitQueryLocked(c *NativeWikiNamespaceA0Call) error {
	n := c.n
	if n == nil || n.read == nil || n.read.attempted || n.read.done || len(n.records) != 0 {
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	n.read.attempted = true
	return nil
}

func (p *nativeA0Pool) nConsume(db *gorm.DB, kind types.NativeWikiNamespaceNSQL, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	r := n.read
	if r == nil || r.kind != kind || c.queries == 0 || len(c.rows) != c.queries || r.rows != c.rows[len(c.rows)-1] || r.done || r.consuming || !r.attempted || s.driverInFlight != 0 || r.rows == nil {
		s.mu.Unlock()
		return errors.Join(cause, p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal))
	}
	r.consuming = true
	rows := r.rows
	s.mu.Unlock()
	closed := errors.Join(rows.Close(), rows.Err())
	err = errors.Join(cause, closed)
	s.mu.Lock()
	r.consuming = false
	r.done = true
	if err == nil && kind != 0 && len(n.stack) > 0 && r.depth == len(n.stack) {
		n.stack[len(n.stack)-1].sqls++
	}
	n.causes = append(n.causes, err)
	s.mu.Unlock()
	if err != nil {
		return p.nPoison(err)
	}
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNReadBegin(db *gorm.DB, kb string, kind types.NativeWikiNamespaceNSQL) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if kb == "" && kind == types.NativeWikiNamespaceNRevocationSQL {
		kb = n.kb
	}
	if kb != n.kb || kind == 0 || len(n.stack) == 0 || len(n.records) != 0 || n.read != nil {
		s.mu.Unlock()
		return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	if c.role == NativeWikiNamespaceKBs && kind == types.NativeWikiNamespaceNEvaluationSQL && !n.ownerStamped &&
		!(p.enabledSnapshotViewLocked(c, db) &&
			n.index == 0 && len(n.sequence) > 0 && n.sequence[0] == types.NativeWikiNamespaceNEvaluationSQL &&
			len(n.stack) == 2 && n.stack[0].kind == types.NativeWikiNamespaceNPrivateBusiness && n.stack[1].kind == types.NativeWikiNamespaceNEvaluationBusiness) {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	if n.index < len(n.sequence) && n.sequence[n.index] == types.NativeWikiNamespaceNHandoffSQL && kind == types.NativeWikiNamespaceNTenantSQL {
		n.index++
	}
	if n.index >= len(n.sequence) || n.sequence[n.index] != kind {
		s.mu.Unlock()
		return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	frame := n.stack[len(n.stack)-1]
	if nativeNBusinessSQL(frame.kind) != kind {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.index++
	n.read = &nativeDefaultNamespaceRead{kind: kind, depth: len(n.stack)}
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNConsumerDone(db *gorm.DB, kb string, kind types.NativeWikiNamespaceNSQL, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	if kb == "" && kind == types.NativeWikiNamespaceNRevocationSQL {
		kb = c.n.kb
	}
	if kb != c.n.kb {
		return errors.Join(cause, p.nPoison(ErrForbidden))
	}
	return p.nConsume(db, kind, cause)
}

func (p *nativeA0Pool) NativeWikiNamespaceNBusinessBegin(db *gorm.DB, id, kb string, kind types.NativeWikiNamespaceNBusiness) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if c.role < NativeWikiNamespaceKBs || kb != "" && kb != n.kb || id != "" && id != n.id || kind == 0 || kind > types.NativeWikiNamespaceNDeniedBusiness || n.helpers >= 32 || len(n.records) != 0 || n.read != nil {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	if !nativeNChildAllowed(c, n, kind) {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.helpers++
	n.stack = append(n.stack, nativeDefaultNamespaceBusiness{kind: kind, id: id, kb: kb})
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNBusinessEnd(db *gorm.DB, id, kb string, kind types.NativeWikiNamespaceNBusiness, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	expected := nativeDefaultNamespaceBusiness{kind: kind, id: id, kb: kb}
	if len(n.stack) == 0 || (n.stack[len(n.stack)-1].kind != expected.kind || n.stack[len(n.stack)-1].id != id || n.stack[len(n.stack)-1].kb != kb) || len(n.records) != 0 || cause == nil && n.read != nil && !n.read.done {
		s.mu.Unlock()
		return errors.Join(cause, p.nPoison(ErrForbidden))
	}
	if cause == nil && !n.stack[len(n.stack)-1].complete(n) {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	if n.read != nil && n.read.depth == len(n.stack) && n.read.done {
		n.read = nil
	}
	n.stack = n.stack[:len(n.stack)-1]
	if len(n.stack) > 0 {
		n.stack[len(n.stack)-1].children[kind]++
	} else {
		n.hookChildren[kind]++
	}
	if cause != nil {
		n.causes = append(n.causes, cause)
	}
	s.mu.Unlock()
	return p.nPoison(cause)
}

func (p *nativeA0Pool) NativeWikiNamespaceNObservationBegin(ctx context.Context, kind types.NativeWikiNamespaceNObservation, b types.NativeWikiNamespaceNBinding) (types.NativeWikiNamespaceNBinding, error) {
	if p == nil || p.provenance == nil {
		return b, ErrForbidden
	}
	db := &gorm.DB{Config: p.provenance.frameConfig, Statement: &gorm.Statement{Context: ctx, ConnPool: p}}
	c, err := p.nCall(db)
	if err != nil {
		return b, err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if c.role < NativeWikiNamespaceKBs || n.events >= 8 || kind == 0 || kind >= types.NativeWikiNamespaceNWebRecord || b.KB != n.kb || b.ID != "" && b.ID != n.id || n.read != nil && !n.read.done {
		s.mu.Unlock()
		return b, p.nPoison(ErrForbidden)
	}
	if b.Tenant != 0 && b.Tenant != n.tenant {
		s.mu.Unlock()
		return b, p.nPoison(ErrForbidden)
	}
	b.Tenant = n.tenant
	if kind == types.NativeWikiNamespaceNDocumentRecord || kind == types.NativeWikiNamespaceNAssetRecord {
		b.Source = n.docStamp
	}
	if kind == types.NativeWikiNamespaceNHandoffRecord {
		if !n.handoffVerified {
			s.mu.Unlock()
			return b, p.nPoison(ErrForbidden)
		}
		b.Source = n.handoff.Source
		b.Attempt = n.handoff.Attempt
		b.Manifest = n.handoff.Manifest
		b.FileHash = n.handoff.FileHash
	}
	if kind == types.NativeWikiNamespaceNKBRecord || kind == types.NativeWikiNamespaceNPrivateRecord {
		b.Owner = n.owner
	}
	if b.Tenant != 0 && b.Tenant != n.tenant {
		s.mu.Unlock()
		return b, p.nPoison(ErrForbidden)
	}
	n.events++
	if d := p.provenance.n.d1; d != nil {
		charge := uint64(512 + 4*(len(b.ID)+len(b.KB)+len(b.Owner)+len(b.Source)+len(b.Attempt)+len(b.Manifest)+len(b.FileHash)))
		if err := d.reserveEncoded(charge); err != nil {
			s.poison = s.poisonJoin(43, err)
			s.mu.Unlock()
			return b, err
		}
		if err := d.addAffected(1, b.KB, 0); err != nil {
			s.poison = s.poisonJoin(43, err)
			s.mu.Unlock()
			return b, err
		}
		if err := d.addAffected(2, b.ID, 0); err != nil {
			s.poison = s.poisonJoin(43, err)
			s.mu.Unlock()
			return b, err
		}
		if kind == types.NativeWikiNamespaceNHandoffRecord {
			if err := d.addAffected(5, b.Source, 0); err != nil {
				s.poison = s.poisonJoin(43, err)
				s.mu.Unlock()
				return b, err
			}
		}
	}
	n.records = append(n.records, nativeDefaultNamespaceRecord{kind, b})
	s.mu.Unlock()
	return b, nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNObservationDone(ctx context.Context, kind types.NativeWikiNamespaceNObservation, b types.NativeWikiNamespaceNBinding) error {
	if p == nil || p.provenance == nil {
		return ErrForbidden
	}
	db := &gorm.DB{Config: p.provenance.frameConfig, Statement: &gorm.Statement{Context: ctx, ConnPool: p}}
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	r := nativeDefaultNamespaceRecord{kind, b}
	if len(n.records) == 0 || n.records[len(n.records)-1] != r {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.records = n.records[:len(n.records)-1]
	if len(n.stack) > 0 {
		n.stack[len(n.stack)-1].observations[kind]++
	}
	if n.bindings == nil {
		n.bindings = map[types.NativeWikiNamespaceNObservation]map[string]types.NativeWikiNamespaceNBinding{}
	}
	if n.bindings[kind] == nil {
		n.bindings[kind] = map[string]types.NativeWikiNamespaceNBinding{}
	}
	key := b.ID
	if key == "" {
		key = b.KB
	}
	old, exists := n.bindings[kind][key]
	if exists && old != b {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.bindings[kind][key] = b
	s.mu.Unlock()
	return nil
}

func nativeNExactHook(db *gorm.DB, buffer any) bool {
	if db == nil || db.Statement == nil || db.Statement.CurDestIndex != 0 || db.Statement.Dest != buffer {
		return false
	}
	v := db.Statement.ReflectValue
	return v.IsValid() && v.Kind() == reflect.Struct && v.CanAddr() && v.Addr().Interface() == buffer
}

func (p *nativeA0Pool) NativeWikiNamespaceNHookEnter(db *gorm.DB, id, kb string, buffer any) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	if !nativeNExactHook(db, buffer) || c.n.entered || c.n.id != id || c.n.kb != kb {
		return p.nPoison(ErrForbidden)
	}
	if c.n.enabledD1Scan != nil || c.n.enabledD1AfterQuery != nil || c.n.enabledD1Issue != nil {
		return p.nPoison(ErrForbidden)
	}
	switch row := buffer.(type) {
	case *types.KnowledgeBase:
		c.n.tenant = row.TenantID
	case *types.Knowledge:
		c.n.tenant = row.TenantID
		if d := p.provenance.n.d1; d != nil {
			if err := d.chargeDocumentStamp(row); err != nil {
				return p.nPoison(err)
			}
		}
		c.n.docStamp = types.NativeWikiNamespaceDocumentStamp(row)
		prefix := p.provenance.n.d1 != nil && p.state.rootRead && p.provenance.n.d1.phase == types.NativeWikiNamespaceD1PhasePrefix
		if enabled := p.provenance.n.enabled; enabled != nil {
			if enabled.documentStamp != "" && enabled.documentStamp != c.n.docStamp {
				return p.nPoison(ErrForbidden)
			}
			enabled.documentStamp = c.n.docStamp
		} else if !prefix && c.n.docStamp != p.provenance.n.check.expectedMaterials[id] {
			return p.nPoison(ErrForbidden)
		}
	default:
		return p.nPoison(ErrForbidden)
	}
	validTenant := c.n.tenant != 0
	if enabled := p.provenance.n.enabled; enabled != nil {
		validTenant = validTenant && enabled.persisted.Count == 1 && enabled.persisted.KB == kb && enabled.persisted.Tenant == c.n.tenant
	} else {
		validTenant = validTenant && p.provenance.n.check.originKBs[kb] == c.n.tenant
	}
	if !validTenant {
		return p.nPoison(ErrForbidden)
	}
	if err = p.nConsume(db, 0, nil); err != nil {
		return err
	}
	p.state.mu.Lock()
	c.n.read = nil
	c.n.entered = true
	c.n.buffer = buffer
	p.state.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNHookExit(db *gorm.DB, id, kb string, buffer any, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if n.enabledD1Scan != nil || n.enabledD1AfterQuery != nil || n.enabledD1Issue != nil {
		s.mu.Unlock()
		return errors.Join(cause, p.nPoison(ErrForbidden))
	}
	if !n.entered || n.exited || n.buffer != buffer || id != n.id || kb != n.kb || len(n.stack) != 0 || len(n.records) != 0 || cause == nil && n.read != nil && !n.read.done {
		s.mu.Unlock()
		return errors.Join(cause, p.nPoison(ErrForbidden))
	}
	if cause == nil {
		if c.role == NativeWikiNamespaceKBs {
			if !n.ownerStamped || n.hookChildren[types.NativeWikiNamespaceNOwnerBusiness] != 1 || n.hookChildren[types.NativeWikiNamespaceNPrivateBusiness] != 1 || n.hookChildren[types.NativeWikiNamespaceNAssetBusiness] != 1 || n.hookChildren[types.NativeWikiNamespaceNSourceBusiness] != 1 {
				s.mu.Unlock()
				return p.nPoison(ErrForbidden)
			}
		} else if n.hookChildren[types.NativeWikiNamespaceNAssetBusiness] != 1 || n.hookChildren[types.NativeWikiNamespaceNSourceBusiness] != 1 {
			s.mu.Unlock()
			return p.nPoison(ErrForbidden)
		}
	}
	n.exited = true
	s.mu.Unlock()
	return p.nPoison(cause)
}

func CheckNativeWikiNamespaceNService(frame *gorm.DB, role NativeWikiNamespaceA0Role, service any, constructing bool) error {
	if frame == nil || frame.Statement == nil {
		return ErrForbidden
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.protocol != types.NativeWikiNamespaceProtocolN || p.provenance.kb != nil || frame.ConnPool != p || frame.Config != p.provenance.frameConfig || !nativeA0IdentityValid(p.state, p.provenance.identity) || role < NativeWikiNamespaceA0Users || role > NativeWikiNamespaceDocuments || !nativeA0NominalService(service, role) || p.provenance.n.services[int(role)-1] != service {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := p.provenance.n.inventory.Check(p.provenance.root, true); err != nil {
		return err
	}
	check, ok := service.(interface{ CheckNativeWikiNamespaceNRoot(*gorm.DB) error })
	if !ok {
		return ErrForbidden
	}
	if err := check.CheckNativeWikiNamespaceNRoot(p.provenance.root); err != nil {
		return err
	}
	p.state.mu.Lock()
	phase := p.state.phase
	p.state.mu.Unlock()
	if constructing {
		if err := p.provenance.n.inventory.Check(frame, false); err != nil {
			return err
		}
		if phase != nativeA0Constructing {
			return ErrNativeWikiNamespaceExpired
		}
		return nil
	}
	if phase != nativeA0Active {
		return ErrNativeWikiNamespaceExpired
	}
	return p.nCheckFrame(frame)
}

func CheckNativeWikiNamespaceNRepositoryFactory(frame, root *gorm.DB) error {
	if frame == nil || frame.Statement == nil {
		return ErrForbidden
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || frame.ConnPool != p || frame.Config != p.provenance.frameConfig || root == nil || root.Config != p.provenance.rootConfig {
		return ErrForbidden
	}
	actual, err := nativeA0Root(root)
	if err != nil {
		return err
	}
	if actual != p.provenance.rootPool {
		return ErrForbidden
	}
	p.state.mu.Lock()
	valid := p.state.phase == nativeA0Constructing && nativeA0IdentityValid(p.state, p.provenance.identity)
	p.state.mu.Unlock()
	if !valid {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

func CheckNativeWikiNamespaceNRepositoryRead(frame *gorm.DB, ctx context.Context, role NativeWikiNamespaceA0Role, root *gorm.DB) error {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return ErrForbidden
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil {
		return ErrForbidden
	}
	original, err := nativeA0Root(root)
	if err != nil {
		return err
	}
	if original != p.provenance.rootPool || root.Config != p.provenance.rootConfig {
		return ErrForbidden
	}
	view := frame.Session(&gorm.Session{NewDB: true, Context: ctx})
	c, err := p.nCall(view)
	if err != nil {
		return err
	}
	if c.role != role {
		return p.nPoison(ErrForbidden)
	}
	return nil
}

func BeginNativeWikiNamespaceNFacadeRead(frame *gorm.DB, ctx context.Context, role NativeWikiNamespaceA0Role, service any, id string) (*NativeWikiNamespaceA0Call, error) {
	if ctx == nil {
		return nil, ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := CheckNativeWikiNamespaceNService(frame, role, service, false); err != nil {
		return nil, err
	}
	p := frame.Statement.ConnPool.(*nativeA0Pool)
	s := p.state
	if ctx.Value(nativeA0FrameKey{}) != s.identity || ctx.Value(nativeA0CallKey{}) != nil {
		return nil, p.nPoison(ErrForbidden)
	}
	if err := p.nCheckContext(ctx); err != nil {
		return nil, p.nPoison(err)
	}
	c, err := p.nReserveFacade(ctx, role, id)
	if err != nil {
		return nil, err
	}
	if s.rootRead {
		if err = s.beginD1Call(c); err != nil {
			return nil, p.abortD1Admission(c, err)
		}
		s.mu.Lock()
		valid := s.current == c && s.phase == nativeA0Active && s.tx != nil && !s.pendingBegin && s.rootBusy && s.poison == nil && c.ctx.Err() == nil
		cause := errors.Join(s.poison, c.ctx.Err())
		if valid {
			c.admitting = false
		}
		s.mu.Unlock()
		if !valid {
			return nil, p.abortD1Admission(c, errors.Join(cause, ErrNativeWikiNamespaceExpired))
		}
	}
	return c, nil
}

// All input/phase admission and the call reservation are one locked step,
// before any root BeginTx request can be delivered to the resource owner.
func (p *nativeA0Pool) nReserveFacade(ctx context.Context, role NativeWikiNamespaceA0Role, id string) (*NativeWikiNamespaceA0Call, error) {
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.provenance.n.check.webPending != nil {
		s.poison = s.poisonJoin(44, ErrNativeWikiNamespaceUnsupportedTerminal)
		return nil, ErrNativeWikiNamespaceUnsupportedTerminal
	}
	if s.current != nil || s.driverInFlight != 0 || s.rootRead && s.rootBusy {
		s.poison = s.poisonJoin(44, ErrNativeWikiNamespaceBusy)
		return nil, ErrNativeWikiNamespaceBusy
	}
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil && !s.rootRead || s.rootRead && s.tx != nil || ctx.Err() != nil {
		err := errors.Join(ErrNativeWikiNamespaceExpired, s.poison, ctx.Err())
		if s.rootRead {
			s.poison = s.poisonJoin(44, err)
		}
		return nil, err
	}
	if (role == NativeWikiNamespaceA0Users || role == NativeWikiNamespaceA0Members) && id != p.provenance.n.check.workspaces.principal.ID {
		if s.rootRead {
			s.poison = s.poisonJoin(44, ErrForbidden)
		}
		return nil, ErrForbidden
	}
	if d := p.provenance.n.d1; d != nil {
		if err := d.reserveEncoded(2048); err != nil {
			s.poison = s.poisonJoin(44, err)
			return nil, err
		}
	}
	n := &nativeDefaultNamespaceCall{id: id, kb: p.provenance.n.check.request.KB, queryCap: 1, read: &nativeDefaultNamespaceRead{}}
	local := types.LocalSourceContentRead(ctx)
	if role == NativeWikiNamespaceKBs {
		if id != "" && p.provenance.n.check.originKBs[id] == 0 {
			if s.rootRead {
				s.poison = s.poisonJoin(44, ErrForbidden)
			}
			return nil, ErrForbidden
		}
		n.id = ""
		n.kb = id
		n.queryCap = 9
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
		if local {
			n.queryCap = 7
			n.sequence = append(n.sequence[:5], types.NativeWikiNamespaceNLocalSQL)
		}
	} else if role == NativeWikiNamespaceDocuments {
		if p.provenance.n.d1 != nil && s.rootRead && p.provenance.n.d1.phase == types.NativeWikiNamespaceD1PhasePrefix {
			// This is only an input candidate. The real direct-ID model hook
			// verifies its persisted KB/tenant and all original source guards.
			kb, exists := p.provenance.n.d1.candidates[id]
			if !exists || kb == "" {
				s.poison = s.poisonJoin(44, ErrForbidden)
				return nil, ErrForbidden
			}
			n.kb = kb
		} else {
			binding, exists := p.provenance.n.check.expectedDocs[id]
			if !exists {
				if s.rootRead {
					s.poison = s.poisonJoin(44, ErrForbidden)
				}
				return nil, ErrForbidden
			}
			n.kb = binding.kb
		}

		n.queryCap = 9
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNAssetSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNRevocationSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNHandoffSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
		if local {
			n.queryCap = 6
			n.sequence = append(n.sequence[:4], types.NativeWikiNamespaceNLocalSQL)
		}
	}
	callCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	finishCancel := func() { cancel(); stop() }
	c := &NativeWikiNamespaceA0Call{n: n, identity: s.identity, state: s, role: role, cancel: finishCancel}
	c.ctx = context.WithValue(callCtx, nativeA0CallKey{}, c)
	s.current = c
	if s.rootRead {
		s.rootBusy = true
		c.admitting = true
	}
	return c, nil
}

func (p *nativeA0Pool) abortD1Admission(c *NativeWikiNamespaceA0Call, cause error) error {
	s := p.state
	s.mu.Lock()
	valid := s.current == c && c != nil && c.admitting && c.n != nil && c.queries == 0 && len(c.rows) == 0 && len(c.n.stack) == 0 && len(c.n.records) == 0
	if valid {
		c.admitting = false
		c.admissionFailed = true
	}
	s.mu.Unlock()
	if !valid {
		return s.quarantineD1Handshake(errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal))
	}
	// The native delegate was never entered. This settles only its reserved
	// admission; it does not fabricate a native return or consumer success.
	return c.Finish(cause)
}

func CheckNativeWikiNamespaceNResult(frame *gorm.DB, ctx context.Context, role NativeWikiNamespaceA0Role, id string, value any) error {
	if frame == nil || frame.Statement == nil {
		return ErrForbidden
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok {
		return ErrForbidden
	}
	c, err := p.nCall(frame.Session(&gorm.Session{NewDB: true, Context: ctx}))
	if err != nil {
		return err
	}
	if c.role != role {
		return p.nPoison(ErrForbidden)
	}
	if role == NativeWikiNamespaceKBs {
		row, ok := value.(*types.KnowledgeBase)
		if !ok || row == nil || row.ID != id || !c.n.exited || c.n.buffer != row {
			return p.nPoison(ErrForbidden)
		}
	}
	if role == NativeWikiNamespaceDocuments {
		row, ok := value.(*types.Knowledge)
		if !ok || row == nil || row.ID != id || row.KnowledgeBaseID != c.n.kb || !c.n.exited || c.n.buffer != row {
			return p.nPoison(ErrForbidden)
		}
	}
	return nil
}

// Only the fixed service defer calls this after native return/panic. It is not
// a consumer-close signal usable while the actual native method is still live.
func CompleteNativeWikiNamespaceNFacadeRead(call *NativeWikiNamespaceA0Call, cause error) error {
	if call == nil || call.n == nil {
		return errors.Join(cause, ErrForbidden)
	}
	call.state.mu.Lock()
	if cause == nil && (len(call.n.stack) != 0 || len(call.n.records) != 0 || call.n.read != nil && call.n.read.consuming) {
		call.state.poison = call.state.poisonJoin(45, ErrNativeWikiNamespaceUnsupportedTerminal)
		call.state.mu.Unlock()
		return ErrNativeWikiNamespaceUnsupportedTerminal
	}
	call.n.returned = true
	call.state.mu.Unlock()
	return call.Finish(cause)
}

func (p *nativeA0Pool) NativeWikiNamespaceNPrivateOwner(db *gorm.DB, kb, owner string) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if kb != n.kb || len(n.stack) == 0 || n.stack[len(n.stack)-1].kind != types.NativeWikiNamespaceNOwnerBusiness || n.read == nil || !n.read.done || n.read.kind != types.NativeWikiNamespaceNOwnerSQL || n.ownerSeen && n.owner != owner {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.stack[len(n.stack)-1].fact = true
	n.ownerSeen = true
	n.owner = owner
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNKBOwnerStamped(db *gorm.DB, k *types.KnowledgeBase) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if c.role != NativeWikiNamespaceKBs || n.buffer != k || !n.ownerSeen || n.ownerStamped || k == nil || k.PrivateOwnerID != n.owner {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.ownerStamped = true
	s.mu.Unlock()
	return nil
}

func nativeNBusinessSQL(kind types.NativeWikiNamespaceNBusiness) types.NativeWikiNamespaceNSQL {
	switch kind {
	case types.NativeWikiNamespaceNOwnerBusiness:
		return types.NativeWikiNamespaceNOwnerSQL
	case types.NativeWikiNamespaceNEvaluationBusiness:
		return types.NativeWikiNamespaceNEvaluationSQL
	case types.NativeWikiNamespaceNAssetBusiness:
		return types.NativeWikiNamespaceNAssetSQL
	case types.NativeWikiNamespaceNRevocationBusiness:
		return types.NativeWikiNamespaceNRevocationSQL
	case types.NativeWikiNamespaceNClassificationBusiness:
		return types.NativeWikiNamespaceNClassificationSQL
	case types.NativeWikiNamespaceNLocalBusiness:
		return types.NativeWikiNamespaceNLocalSQL
	case types.NativeWikiNamespaceNHandoffBusiness:
		return types.NativeWikiNamespaceNHandoffSQL
	case types.NativeWikiNamespaceNTenantBusiness:
		return types.NativeWikiNamespaceNTenantSQL
	case types.NativeWikiNamespaceNDeniedBusiness:
		return types.NativeWikiNamespaceNDeniedSQL
	}
	return 0
}

func nativeNChildAllowed(c *NativeWikiNamespaceA0Call, n *nativeDefaultNamespaceCall, kind types.NativeWikiNamespaceNBusiness) bool {
	if !n.entered || n.exited {
		return false
	}
	if len(n.stack) == 0 {
		if n.released != 0 {
			switch n.released {
			case types.NativeWikiNamespaceD1ReleasedOwner:
				return kind == types.NativeWikiNamespaceNOwnerBusiness && n.hookChildren[kind] == 0
			case types.NativeWikiNamespaceD1ReleasedPrivate:
				return kind == types.NativeWikiNamespaceNPrivateBusiness && n.hookChildren[kind] == 0
			case types.NativeWikiNamespaceD1ReleasedSource:
				return (kind == types.NativeWikiNamespaceNAssetBusiness || kind == types.NativeWikiNamespaceNSourceBusiness) && n.hookChildren[kind] == 0
			case types.NativeWikiNamespaceD1ReleasedHandoff:
				return kind == types.NativeWikiNamespaceNHandoffBusiness && n.hookChildren[kind] == 0
			}
			return false
		}
		if kind == types.NativeWikiNamespaceNAssetBusiness || kind == types.NativeWikiNamespaceNSourceBusiness {
			return true
		}
		return c.role == NativeWikiNamespaceKBs && (kind == types.NativeWikiNamespaceNOwnerBusiness || kind == types.NativeWikiNamespaceNPrivateBusiness)
	}
	switch n.stack[len(n.stack)-1].kind {
	case types.NativeWikiNamespaceNPrivateBusiness:
		return kind == types.NativeWikiNamespaceNOwnerBusiness || kind == types.NativeWikiNamespaceNEvaluationBusiness
	case types.NativeWikiNamespaceNSourceBusiness:
		return kind == types.NativeWikiNamespaceNPrivateBusiness || kind == types.NativeWikiNamespaceNRevocationBusiness || kind == types.NativeWikiNamespaceNClassificationBusiness || kind == types.NativeWikiNamespaceNHandoffBusiness || kind == types.NativeWikiNamespaceNLocalBusiness || kind == types.NativeWikiNamespaceNTenantBusiness || kind == types.NativeWikiNamespaceNDeniedBusiness
	}
	return false
}

func (f nativeDefaultNamespaceBusiness) complete(n *nativeDefaultNamespaceCall) bool {
	owner, evaluation, private, revocation, classification, local, tenant, denied, handoff := types.NativeWikiNamespaceNOwnerBusiness, types.NativeWikiNamespaceNEvaluationBusiness, types.NativeWikiNamespaceNPrivateBusiness, types.NativeWikiNamespaceNRevocationBusiness, types.NativeWikiNamespaceNClassificationBusiness, types.NativeWikiNamespaceNLocalBusiness, types.NativeWikiNamespaceNTenantBusiness, types.NativeWikiNamespaceNDeniedBusiness, types.NativeWikiNamespaceNHandoffBusiness
	switch f.kind {
	case owner:
		return f.sqls == 1 && f.fact
	case evaluation, revocation:
		return f.sqls == 1 || f.kind == revocation && f.id == "" && f.sqls == 0
	case classification, tenant:
		return f.sqls == 1 && f.fact
	case handoff:
		return f.sqls == 1
	case private:
		return f.sqls == 0 && f.children[evaluation] == 1 && f.children[owner] == 1 && ((n.owner == "" && f.observations[types.NativeWikiNamespaceNKBRecord] == 0) || (n.owner != "" && f.observations[types.NativeWikiNamespaceNKBRecord] == 1))
	case types.NativeWikiNamespaceNAssetBusiness:
		if f.id == "" {
			return f.sqls == 0
		}
		return f.sqls == 1 && f.observations[types.NativeWikiNamespaceNAssetRecord] == 1 && f.observations[types.NativeWikiNamespaceNDocumentRecord] == 1
	case local:
		return f.sqls == 1 && f.observations[types.NativeWikiNamespaceNKBRecord] == 1 && ((f.id == "" && f.observations[types.NativeWikiNamespaceNDocumentRecord] == 0) || (f.id != "" && f.observations[types.NativeWikiNamespaceNDocumentRecord] == 1))
	case denied:
		return f.sqls == 1 && f.observations[types.NativeWikiNamespaceNKBRecord] == 1 && ((f.id == "" && f.observations[types.NativeWikiNamespaceNDocumentRecord] == 0) || (f.id != "" && f.observations[types.NativeWikiNamespaceNDocumentRecord] == 1))
	case types.NativeWikiNamespaceNSourceBusiness:
		if f.children[private] != 1 || f.children[revocation] != 1 {
			return false
		}
		if f.children[local] == 1 {
			return f.children[classification] == 0 && f.children[tenant] == 0 && f.children[denied] == 0 && f.children[handoff] == 0
		}
		if f.children[classification] != 1 || n.sourceExact {
			return false
		}
		if n.sourcePersonal && (f.children[handoff] != 1 || f.observations[types.NativeWikiNamespaceNHandoffRecord] != 1) {
			return false
		}
		if !n.sourceManaged {
			return f.children[tenant] == 0 && f.children[denied] == 0
		}
		if f.children[tenant] != 1 {
			return false
		}
		if f.id == "" && n.tenant != 0 && f.children[denied] == 0 {
			return f.observations[types.NativeWikiNamespaceNKBRecord] == 1
		}
		return f.children[denied] == 1
	}
	return false
}

func (p *nativeA0Pool) NativeWikiNamespaceNSourceClassified(db *gorm.DB, kb string, personal, exact, managed bool) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if kb != n.kb || len(n.stack) == 0 || n.stack[len(n.stack)-1].kind != types.NativeWikiNamespaceNClassificationBusiness || n.read == nil || !n.read.done || n.read.kind != types.NativeWikiNamespaceNClassificationSQL {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.stack[len(n.stack)-1].fact = true
	n.sourcePersonal = personal
	n.sourceExact = exact
	n.sourceManaged = managed
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNManagedTenant(db *gorm.DB, kb string, tenant uint64) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if kb != n.kb || tenant != n.tenant || len(n.stack) == 0 || n.stack[len(n.stack)-1].kind != types.NativeWikiNamespaceNTenantBusiness || n.read == nil || !n.read.done || n.read.kind != types.NativeWikiNamespaceNTenantSQL {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.stack[len(n.stack)-1].fact = true
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeWikiNamespaceNHandoffVerified(db *gorm.DB, b types.NativeWikiNamespaceNBinding) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if b.ID != n.id || b.KB != n.kb || b.Tenant != n.tenant || b.Source == "" || b.Attempt == "" || b.Manifest == "" || b.FileHash == "" || len(n.stack) == 0 || n.stack[len(n.stack)-1].kind != types.NativeWikiNamespaceNHandoffBusiness || n.read == nil || !n.read.done || n.read.kind != types.NativeWikiNamespaceNHandoffSQL {
		s.mu.Unlock()
		return p.nPoison(ErrForbidden)
	}
	n.handoffVerified = true
	n.handoff = b
	s.mu.Unlock()
	return nil
}
