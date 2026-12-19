package access

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type nativeEnabledD1AfterQueryState struct {
	modelKind types.NativeEnabledModelKind
	view      *gorm.DB
	statement *gorm.Statement
	dest      *types.Knowledge
	kbDest    *types.KnowledgeBase
	consumed  bool
}

// Sealed single-use owner state for the enabled Knowledge material scan.
type nativeEnabledD1ScanState struct {
	modelKind      types.NativeEnabledModelKind
	terminal       types.NativeWikiNamespaceD1Terminal
	frame, view    *gorm.DB
	statement      *gorm.Statement
	dest           *types.Knowledge
	kbDest         *types.KnowledgeBase
	ctx            context.Context
	id, kb         string
	tenant         uint64
	queryTenant    uint64
	hasQueryTenant bool
	header         types.NativeWikiNamespaceD1Header
	predicate      types.NativeWikiNamespaceD1Predicate
	afterQuery     bool
	hookDB         *gorm.DB
	hookEntered    bool
	hookExited     bool
}

func (s *nativeEnabledD1ScanState) expectation() types.NativeEnabledKnowledgeHookExpectation {
	if s == nil {
		return types.NativeEnabledKnowledgeHookExpectation{}
	}
	return types.NativeEnabledKnowledgeHookExpectation{ModelKind: s.modelKind, Frame: s.frame, View: s.view, Statement: s.statement,
		Dest: s.dest, KBDest: s.kbDest, Context: s.ctx, ID: s.id, KB: s.kb, Tenant: s.tenant, Header: s.header, Predicate: s.predicate}
}

func (s *nativeEnabledD1ScanState) viewMatches(v types.NativeEnabledKnowledgeHookExpectation) bool {
	if s == nil || v != s.expectation() {
		return false
	}
	if s.modelKind == types.NativeEnabledModelKnowledgeBase {
		return s.frame != nil && s.view != nil && s.statement != nil && s.kbDest != nil && s.dest == nil && s.ctx != nil
	}
	return s.frame != nil && s.view != nil && s.statement != nil && s.dest != nil && s.kbDest == nil && s.ctx != nil
}

// NativeEnabledD1TerminalScanBegin rebinds the sealed already-issued Document
// terminal once, under the sole owner lock, before any driver query. The
// scalar record carries only identifiers/header/predicate, never SQL/DB/Tx.
func (p *nativeA0Pool) NativeEnabledD1TerminalScanBegin(terminal types.NativeWikiNamespaceD1Terminal, frame, view *gorm.DB, ctx context.Context, dest *types.Knowledge, tenant *uint64) (types.NativeEnabledD1ScanRecord, error) {
	var zero types.NativeEnabledD1ScanRecord
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || p.provenance.n.d1 == nil {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	if op.owner == nil || frame != op.owner.frame || view == nil || view.Config == nil || view.Statement == nil || view.Statement.DB != view || dest == nil || ctx == nil {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil || c == nil || c.n == nil || c.ctx != ctx || c.role != NativeWikiNamespaceDocuments ||
		ctx.Err() != nil || c.finishing || c.finished || c.n.enabledD1Scan != nil || c.n.enabledD1AfterQuery != nil || s.driverInFlight != 0 ||
		len(c.n.d1) != 1 || c.n.entered || c.n.exited || len(c.n.stack) != 0 || len(c.n.records) != 0 ||
		c.n.read == nil || c.n.read.attempted || c.n.read.rows != nil || c.n.read.done {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	t := c.n.d1[0]
	if t.kind != types.NativeWikiNamespaceD1Document || !t.material || t.done || t.scanned || t.headerOpen || t.read != c.n.read ||
		t.predicate.Kind != t.kind || t.predicate.Count != t.header.Count || t.header.Count == 0 && !t.fenced {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	pin := t.enabled
	if pin == nil || pin.terminal != terminal || pin.kind != types.NativeWikiNamespaceD1Document || pin.ctx != ctx || pin.db != view ||
		pin.db == frame || pin.db == op.owner.frame || !types.CheckNativeEnabledD1ConcreteTerminal(terminal, frame, pin.db, ctx, types.NativeWikiNamespaceD1Document, false) ||
		pin.config != pin.db.Config || pin.db.Statement == nil || pin.db.Statement.DB != pin.db || pin.db.Statement.Context != ctx ||
		pin.db.Statement.ConnPool != p || pin.db.Config.ConnPool != p || pin.db.Statement == frame.Statement ||
		pin.db.Config == frame.Config || frame.Statement == nil || frame.Statement.Context != p.state.ctx || c.ctx != ctx {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	if c.n.id == "" || c.n.kb == "" || c.n.tenant == 0 {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	// The optional original tenant predicate is caller-supplied plain data:
	// it is admitted only when it equals the owner-persisted identity and the
	// caller's original tenant, and only when it is the same value that was
	// bound to the terminal before MaterialBegin.
	if op.persisted.Count != 1 || c.n.tenant != op.persisted.Tenant || c.n.tenant != types.CallerFromContext(op.base).TenantID {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	if tenant != nil && *tenant != c.n.tenant {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	parent := p.provenance.n.d1
	if parent.currentOwner() != op.owner || parent.lifetimes == 0 || parent.phase != types.NativeWikiNamespaceD1PhaseFrame && parent.phase != types.NativeWikiNamespaceD1PhaseFresh ||
		len(c.n.causes) != 0 {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	record := types.NativeEnabledD1ScanRecord{ID: c.n.id, KB: c.n.kb, Tenant: c.n.tenant, Header: t.header, Predicate: t.predicate}
	if tenant != nil {
		record.HasQueryTenant, record.QueryTenant = true, *tenant
	}
	c.n.enabledD1Scan = &nativeEnabledD1ScanState{modelKind: types.NativeEnabledModelKnowledge, terminal: terminal, frame: frame, view: view, statement: view.Statement, dest: dest, ctx: ctx,
		id: record.ID, kb: record.KB, tenant: record.Tenant, queryTenant: record.QueryTenant, hasQueryTenant: record.HasQueryTenant,
		header: record.Header, predicate: record.Predicate}
	// Consumed once; equivalent copies cannot re-pin the terminal.
	t.scanned = true
	c.n.enabledD1Issue = nil
	c.n.enabledCompletion = nil
	return record, nil
}

// NativeEnabledD1TerminalScanEnd settles the single scan binding after the
// synchronous First call returns or panics.
func (p *nativeA0Pool) NativeEnabledD1TerminalScanEnd(terminal types.NativeWikiNamespaceD1Terminal, view *gorm.DB, statement *gorm.Statement, dest *types.Knowledge, cause error, panicked bool) error {
	if p == nil || p.state == nil {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil || c.n == nil || c.n.enabledD1Scan == nil || view == nil || statement == nil ||
		statement != c.n.enabledD1Scan.statement || dest != c.n.enabledD1Scan.dest || c.n.enabledD1AfterQuery != nil {
		s.poison = s.poisonJoin(10, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	scan := c.n.enabledD1Scan
	c.n.enabledD1Scan = nil
	if panicked || scan.hookEntered != scan.hookExited {
		s.poison = s.poisonJoin(10, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return cause
}

// NativeEnabledKnowledgeAfterQueryBegin is the single closed-consumer
// acknowledgement for the enabled material scan. Adapter validation is pure;
// this owner method verifies and consumes the exact real material Rows once.
func (p *nativeA0Pool) NativeEnabledKnowledgeAfterQueryBegin(view *gorm.DB, statement *gorm.Statement, dest *types.Knowledge) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || p.provenance.n.d1 == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	s := p.state
	s.mu.Lock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil || c == nil || c.n == nil || c.ctx == nil || c.finishing || c.finished ||
		c.role != NativeWikiNamespaceDocuments || c.n.enabledD1Scan == nil || c.n.enabledD1AfterQuery != nil || s.driverInFlight != 0 {
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	if op.owner == nil || scan.frame != op.owner.frame || view == nil || view != scan.view || statement == nil || statement != scan.statement ||
		dest == nil || dest != scan.dest || scan.afterQuery || scan.ctx != c.ctx || scan.ctx.Err() != nil ||
		view.Statement != statement || view.Statement.DB != view || view.Statement.Context != scan.ctx ||
		view.Config == nil || view.Statement.ConnPool != p || view.Config.ConnPool != p {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	if len(c.n.d1) == 0 {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	t := c.n.d1[len(c.n.d1)-1]
	if t.kind != types.NativeWikiNamespaceD1Document || !t.material || t.done || t.headerOpen || t.read != c.n.read ||
		c.n.read == nil || t.read.rows == nil || !t.read.attempted {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	s.mu.Unlock()
	// Exactly one real closed-consumer acknowledgement before the witness.
	if err := p.nConsume(view, 0, nil); err != nil {
		s.mu.Lock()
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(c.n.d1) == 0 {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	t = c.n.d1[len(c.n.d1)-1]
	if s.current != c || c.n.enabledD1Scan != scan || scan.afterQuery || !t.read.done || t.done {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan.afterQuery = true
	c.n.enabledD1AfterQuery = &nativeEnabledD1AfterQueryState{modelKind: types.NativeEnabledModelKnowledge, view: view, statement: statement, dest: dest, consumed: true}
	return nil
}

// NativeEnabledKnowledgeAfterQueryEnd settles the trusted adapter interval on
// every return, error and panic.
func (p *nativeA0Pool) NativeEnabledKnowledgeAfterQueryEnd(view *gorm.DB, statement *gorm.Statement, dest *types.Knowledge, entered, exited, panicked bool) error {
	if p == nil || p.state == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil || c.n == nil || c.n.enabledD1Scan == nil || c.n.enabledD1AfterQuery == nil {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	aq := c.n.enabledD1AfterQuery
	if scan.view != view || scan.statement != statement || scan.dest != dest || scan.modelKind != types.NativeEnabledModelKnowledge ||
		aq.modelKind != types.NativeEnabledModelKnowledge || aq.view != view || aq.statement != statement || aq.dest != dest || !scan.afterQuery {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	c.n.enabledD1AfterQuery = nil
	scan.afterQuery = false
	if panicked || entered != exited || entered != scan.hookEntered || exited != scan.hookExited || entered && scan.hookDB == nil {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	return nil
}

// NativeEnabledD1KBTerminalScanBegin rebinds the sealed already-issued
// top-level KnowledgeBase terminal once, under the sole owner lock, before any
// driver query. The scalar record carries only identifiers/header/predicate.
func (p *nativeA0Pool) NativeEnabledD1KBTerminalScanBegin(terminal types.NativeWikiNamespaceD1Terminal, frame, view *gorm.DB, ctx context.Context, dest *types.KnowledgeBase, opts types.NativeEnabledKBScanOptions) (types.NativeEnabledD1KBScanRecord, error) {
	var zero types.NativeEnabledD1KBScanRecord
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || p.provenance.n.d1 == nil {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	if op.owner == nil || frame != op.owner.frame || view == nil || view.Config == nil || view.Statement == nil || view.Statement.DB != view || dest == nil || ctx == nil {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil || c == nil || c.n == nil || c.ctx != ctx || c.role != NativeWikiNamespaceKBs ||
		ctx.Err() != nil || c.finishing || c.finished || c.n.enabledD1Scan != nil || c.n.enabledD1AfterQuery != nil || s.driverInFlight != 0 ||
		len(c.n.d1) != 1 || c.n.entered || c.n.exited || len(c.n.stack) != 0 || len(c.n.records) != 0 ||
		c.n.read == nil || c.n.read.attempted || c.n.read.rows != nil || c.n.read.done {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	t := c.n.d1[0]
	if t.kind != types.NativeWikiNamespaceD1KnowledgeBase || !t.material || t.done || t.scanned || t.headerOpen || t.read != c.n.read ||
		t.predicate.Kind != t.kind || t.predicate.Count != t.header.Count || t.header.Count == 0 && !t.fenced || t.clockKinds > 3 {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	if err := p.enabledKBOptionsLocked(c, opts, t); err != nil {
		return zero, err
	}
	pin := t.enabled
	if pin == nil || pin.terminal != terminal || pin.kind != types.NativeWikiNamespaceD1KnowledgeBase || pin.ctx != ctx || pin.db != view ||
		pin.db == frame || pin.db == op.owner.frame || !types.CheckNativeEnabledD1ConcreteTerminal(terminal, frame, pin.db, ctx, types.NativeWikiNamespaceD1KnowledgeBase, false) ||
		pin.config != pin.db.Config || pin.db.Statement == nil || pin.db.Statement.DB != pin.db || pin.db.Statement.Context != ctx ||
		pin.db.Statement.ConnPool != p || pin.db.Config.ConnPool != p || pin.db.Statement == frame.Statement ||
		pin.db.Config == frame.Config || frame.Statement == nil || frame.Statement.Context != p.state.ctx || c.ctx != ctx {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	if c.n.kb == "" || c.n.tenant == 0 || c.n.kb != op.persisted.KB || c.n.tenant != op.persisted.Tenant || op.persisted.Count != 1 ||
		c.n.tenant != types.CallerFromContext(op.base).TenantID {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	if (opts.Clocks && t.header.Count > 0) != (t.clockKinds&1 != 0) || (opts.Documents && t.header.Count > 0) != (t.clockKinds&2 != 0) {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	parent := p.provenance.n.d1
	if parent.currentOwner() != op.owner || parent.lifetimes == 0 || parent.phase != types.NativeWikiNamespaceD1PhaseFrame && parent.phase != types.NativeWikiNamespaceD1PhaseFresh ||
		len(c.n.causes) != 0 {
		return zero, types.ErrNativeWikiNamespaceD1
	}
	record := types.NativeEnabledD1KBScanRecord{ID: c.n.kb, Tenant: c.n.tenant, Header: t.header, Predicate: t.predicate}
	c.n.enabledD1Scan = &nativeEnabledD1ScanState{modelKind: types.NativeEnabledModelKnowledgeBase, terminal: terminal, frame: frame, view: view,
		statement: view.Statement, kbDest: dest, ctx: ctx, id: record.ID, kb: record.ID, tenant: record.Tenant,
		header: record.Header, predicate: record.Predicate}
	t.scanned = true
	c.n.enabledD1Issue = nil
	c.n.enabledCompletion = nil
	return record, nil
}

// NativeEnabledD1KBTerminalScanEnd settles the single KB scan binding after
// the synchronous First call returns or panics.
func (p *nativeA0Pool) NativeEnabledD1KBTerminalScanEnd(terminal types.NativeWikiNamespaceD1Terminal, view *gorm.DB, statement *gorm.Statement, dest *types.KnowledgeBase, cause error, panicked bool) error {
	if p == nil || p.state == nil {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil || c.n == nil || c.n.enabledD1Scan == nil || c.n.enabledD1Scan.modelKind != types.NativeEnabledModelKnowledgeBase ||
		view == nil || statement == nil || statement != c.n.enabledD1Scan.statement || dest != c.n.enabledD1Scan.kbDest || c.n.enabledD1AfterQuery != nil {
		s.poison = s.poisonJoin(10, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	scan := c.n.enabledD1Scan
	c.n.enabledD1Scan = nil
	if panicked || scan.hookEntered != scan.hookExited {
		s.poison = s.poisonJoin(10, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return cause
}

// NativeEnabledKnowledgeBaseAfterQueryBegin is the single closed-consumer
// acknowledgement for the enabled KB material scan.
func (p *nativeA0Pool) NativeEnabledKnowledgeBaseAfterQueryBegin(view *gorm.DB, statement *gorm.Statement, dest *types.KnowledgeBase) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || p.provenance.n.d1 == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	s := p.state
	s.mu.Lock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil || c == nil || c.n == nil || c.ctx == nil || c.finishing || c.finished ||
		c.role != NativeWikiNamespaceKBs || c.n.enabledD1Scan == nil || c.n.enabledD1Scan.modelKind != types.NativeEnabledModelKnowledgeBase ||
		c.n.enabledD1AfterQuery != nil || s.driverInFlight != 0 {
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	if op.owner == nil || scan.frame != op.owner.frame || view == nil || view != scan.view || statement == nil || statement != scan.statement ||
		dest == nil || dest != scan.kbDest || scan.afterQuery || scan.ctx != c.ctx || scan.ctx.Err() != nil ||
		view.Statement != statement || view.Statement.DB != view || view.Statement.Context != scan.ctx ||
		view.Config == nil || view.Statement.ConnPool != p || view.Config.ConnPool != p {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	if len(c.n.d1) == 0 {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	t := c.n.d1[len(c.n.d1)-1]
	if t.kind != types.NativeWikiNamespaceD1KnowledgeBase || !t.material || t.done || t.headerOpen || t.read != c.n.read ||
		c.n.read == nil || t.read.rows == nil || !t.read.attempted {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	s.mu.Unlock()
	if err := p.nConsume(view, 0, nil); err != nil {
		s.mu.Lock()
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(c.n.d1) == 0 {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	t = c.n.d1[len(c.n.d1)-1]
	if s.current != c || c.n.enabledD1Scan != scan || scan.afterQuery || !t.read.done || t.done {
		s.poison = s.poisonJoin(11, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan.afterQuery = true
	c.n.enabledD1AfterQuery = &nativeEnabledD1AfterQueryState{modelKind: types.NativeEnabledModelKnowledgeBase, view: view, statement: statement, kbDest: dest, consumed: true}
	return nil
}

// NativeEnabledKnowledgeBaseAfterQueryEnd settles the trusted adapter interval
// for the KB material scan on every return, error and panic.
func (p *nativeA0Pool) NativeEnabledKnowledgeBaseAfterQueryEnd(view *gorm.DB, statement *gorm.Statement, dest *types.KnowledgeBase, entered, exited, panicked bool) error {
	if p == nil || p.state == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if c == nil || c.n == nil || c.n.enabledD1Scan == nil || c.n.enabledD1AfterQuery == nil {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	aq := c.n.enabledD1AfterQuery
	if scan.view != view || scan.statement != statement || scan.kbDest != dest || scan.modelKind != types.NativeEnabledModelKnowledgeBase ||
		aq.modelKind != types.NativeEnabledModelKnowledgeBase || aq.view != view || aq.statement != statement || aq.kbDest != dest || !scan.afterQuery {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	c.n.enabledD1AfterQuery = nil
	scan.afterQuery = false
	if panicked || entered != exited || entered != scan.hookEntered || exited != scan.hookExited || entered && scan.hookDB == nil {
		s.poison = s.poisonJoin(12, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	return nil
}

// NativeEnabledKnowledgeBaseHookEnter is the fixed owner entry for the genuine
// KnowledgeBase.AfterFind invoked by the trusted adapter for the top-level
// enabled KB material scan.
func (p *nativeA0Pool) NativeEnabledKnowledgeBaseHookEnter(db *gorm.DB, buffer *types.KnowledgeBase, expected types.NativeEnabledKnowledgeHookExpectation) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if expected.ModelKind != types.NativeEnabledModelKnowledgeBase || buffer == nil || expected.KBDest != buffer {
		return types.ErrNativeWikiNamespaceD1
	}
	if err := types.CheckNativeEnabledKnowledgeHook(db, types.NativeEnabledKnowledgeHookEnter, expected, nil); err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || c == nil || c.n == nil || !nativeA0IdentityValid(s, c.identity) ||
		c.role != NativeWikiNamespaceKBs || c.n.enabledD1Scan == nil || c.n.enabledD1AfterQuery == nil ||
		!c.n.enabledD1Scan.viewMatches(expected) || !c.n.enabledD1Scan.afterQuery {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	if scan.hookEntered || scan.hookExited || scan.hookDB != nil || c.n.entered || c.n.exited || len(c.n.stack) != 0 || len(c.n.records) != 0 ||
		c.n.kb != expected.KB || c.n.tenant != expected.Tenant || c.n.id != "" {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	if buffer.ID != c.n.kb || buffer.TenantID != c.n.tenant {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	if p.provenance.n.enabled.persisted.Count != 1 || p.provenance.n.enabled.persisted.KB != c.n.kb || p.provenance.n.enabled.persisted.Tenant != c.n.tenant {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, ErrForbidden)
		return ErrForbidden
	}
	if len(c.n.d1) == 0 || c.n.d1[len(c.n.d1)-1].read != nil && !c.n.d1[len(c.n.d1)-1].read.done {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	c.n.read = nil
	c.n.entered = true
	c.n.buffer = buffer
	scan.hookDB = db
	scan.hookEntered = true
	s.mu.Unlock()
	return nil
}

// NativeEnabledKnowledgeBaseHookExit is the fixed owner exit for the genuine
// KnowledgeBase.AfterFind invoked by the trusted adapter.
func (p *nativeA0Pool) NativeEnabledKnowledgeBaseHookExit(db *gorm.DB, buffer *types.KnowledgeBase, expected types.NativeEnabledKnowledgeHookExpectation, cause error) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	if expected.ModelKind != types.NativeEnabledModelKnowledgeBase || buffer == nil || expected.KBDest != buffer {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	if err := types.CheckNativeEnabledKnowledgeHook(db, types.NativeEnabledKnowledgeHookExit, expected, cause); err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || c == nil || c.n == nil || c.n.enabledD1Scan == nil ||
		!c.n.enabledD1Scan.viewMatches(expected) || c.n.buffer != buffer || !c.n.entered || c.n.exited ||
		len(c.n.stack) != 0 || len(c.n.records) != 0 || cause == nil && c.n.read != nil && !c.n.read.done {
		s.poison = s.poisonJoin(14, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	scan := c.n.enabledD1Scan
	if cause == nil && (!c.n.ownerStamped || c.n.hookChildren[types.NativeWikiNamespaceNOwnerBusiness] != 1 ||
		c.n.hookChildren[types.NativeWikiNamespaceNPrivateBusiness] != 1 ||
		c.n.hookChildren[types.NativeWikiNamespaceNAssetBusiness] != 1 ||
		c.n.hookChildren[types.NativeWikiNamespaceNSourceBusiness] != 1) {
		s.poison = s.poisonJoin(14, ErrForbidden)
		return ErrForbidden
	}
	c.n.exited = true
	scan.hookExited = true
	return p.nPoison(cause)
}

// enabledWitnessHookLocked authenticates the exact hook transaction against
// the active private scan while the types-owned witness is live.
func (p *nativeA0Pool) enabledWitnessHookLocked(c *NativeWikiNamespaceA0Call, db *gorm.DB, view types.NativeEnabledKnowledgeHookExpectation) bool {
	if c == nil || c.n == nil || db == nil || db.Config == nil || db.Statement == nil {
		return false
	}
	scan := c.n.enabledD1Scan
	if scan == nil || !scan.viewMatches(view) {
		return false
	}
	if db.Statement != scan.statement || db.Statement.DB != scan.view || db.Config == scan.view.Config ||
		db.Config.ConnPool != p || db.Statement.ConnPool != p {
		return false
	}
	if view.Context != c.ctx || scan.ctx != c.ctx || !nativeA0IdentityValid(p.state, c.identity) {
		return false
	}
	if scan.hookDB == nil {
		return !scan.hookExited
	}
	return scan.hookDB == db
}

// NativeEnabledKnowledgeHookEnter is the fixed owner entry for the genuine
// Knowledge.AfterFind invoked by the trusted adapter. It verifies the single
// recorded closed-consumer acknowledgement but never repeats nConsume, and
// performs the existing exact policy/business/stamp sequence on the hook tx.
func (p *nativeA0Pool) NativeEnabledKnowledgeHookEnter(db *gorm.DB, buffer any, expected types.NativeEnabledKnowledgeHookExpectation) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	if err := types.CheckNativeEnabledKnowledgeHook(db, types.NativeEnabledKnowledgeHookEnter, expected, nil); err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || c == nil || c.n == nil || !nativeA0IdentityValid(s, c.identity) ||
		c.role != NativeWikiNamespaceDocuments || c.n.enabledD1Scan == nil || c.n.enabledD1AfterQuery == nil ||
		!c.n.enabledD1Scan.viewMatches(expected) || !c.n.enabledD1Scan.afterQuery {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	scan := c.n.enabledD1Scan
	if scan.hookEntered || scan.hookExited || scan.hookDB != nil || c.n.entered || c.n.exited || len(c.n.stack) != 0 || len(c.n.records) != 0 || c.n.id != expected.ID || c.n.kb != expected.KB || c.n.tenant != expected.Tenant {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	row, ok := buffer.(*types.Knowledge)
	if !ok || row == nil || row.ID != c.n.id || row.KnowledgeBaseID != c.n.kb || row.TenantID != c.n.tenant {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	if p.provenance.n.enabled.persisted.Count != 1 || p.provenance.n.enabled.persisted.KB != c.n.kb || p.provenance.n.enabled.persisted.Tenant != c.n.tenant {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, ErrForbidden)
		return ErrForbidden
	}
	if len(c.n.d1) == 0 || c.n.d1[len(c.n.d1)-1].read != nil && !c.n.d1[len(c.n.d1)-1].read.done {
		s.mu.Unlock()
		s.poison = s.poisonJoin(13, types.ErrNativeWikiNamespaceD1)
		return types.ErrNativeWikiNamespaceD1
	}
	// Acknowledgement was recorded once by the adapter owner Begin. Here only
	// verify it and advance the genuine hook state.
	c.n.read = nil
	c.n.entered = true
	c.n.buffer = buffer
	scan.hookDB = db
	scan.hookEntered = true
	s.mu.Unlock()
	return nil
}

// NativeEnabledKnowledgeHookExit is the fixed owner exit for the genuine
// Knowledge.AfterFind invoked by the trusted adapter.
func (p *nativeA0Pool) NativeEnabledKnowledgeHookExit(db *gorm.DB, buffer any, expected types.NativeEnabledKnowledgeHookExpectation, cause error) error {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	if err := types.CheckNativeEnabledKnowledgeHook(db, types.NativeEnabledKnowledgeHookExit, expected, cause); err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || c == nil || c.n == nil || c.n.enabledD1Scan == nil || !c.n.enabledD1Scan.viewMatches(expected) ||
		c.n.buffer != buffer || !c.n.entered || c.n.exited || len(c.n.stack) != 0 || len(c.n.records) != 0 || cause == nil && c.n.read != nil && !c.n.read.done {
		s.poison = s.poisonJoin(14, types.ErrNativeWikiNamespaceD1)
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	scan := c.n.enabledD1Scan
	if cause == nil && (c.n.hookChildren[types.NativeWikiNamespaceNAssetBusiness] != 1 || c.n.hookChildren[types.NativeWikiNamespaceNSourceBusiness] != 1) {
		s.poison = s.poisonJoin(14, ErrForbidden)
		return ErrForbidden
	}
	c.n.exited = true
	scan.hookExited = true
	return p.nPoison(cause)
}

// enabledHookDerivedLocked admits only derived views created from the exact
// bound GORM hook transaction Config pointer inside the live synchronous
// interval. It never admits an ordinary Session clone or the frame Config.
func (p *nativeA0Pool) enabledHookDerivedLocked(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if c == nil || c.n == nil || db == nil || db.Config == nil || db.Statement == nil {
		return false
	}
	scan := c.n.enabledD1Scan
	if scan == nil || !scan.afterQuery || !scan.hookEntered || scan.hookExited || scan.hookDB == nil || scan.ctx == nil || scan.ctx.Err() != nil {
		return false
	}
	if db.Config == scan.frame.Config || db.Config != scan.hookDB.Config {
		return false
	}
	if db == scan.hookDB {
		return true
	}
	if db.Statement.Context != scan.ctx || db.Statement.ConnPool != p || db.Config.ConnPool != p {
		return false
	}
	if db.ConnPool != nil && db.ConnPool != p {
		return false
	}
	return true
}
