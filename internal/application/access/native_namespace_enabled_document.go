package access

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// Fixed registered name of the trusted legacy read guard plugin (from types);
// access only compares the exact plugin pointer across the released views.
const nativeEnabledLegacyGuardPlugin = "knowhub.feishu_legacy_read_guard"

// The operation retains the composition outside the raw-resource cleanup
// object. The sole existing owner remains responsible for Conn/Tx/Rows and
// independent raw transaction lifetime cancellation.
type nativeEnabledDocumentOperation struct {
	composition    types.NativeEnabledDocumentComposition
	root           *gorm.DB
	base           context.Context
	id             string
	owner          *nativeWikiNamespaceA0Owner
	inventory      *types.NativeWikiKBGuardInventory
	reads          types.NativeEnabledReads
	persisted      types.NativeEnabledDocumentIdentity
	ledger         *nativeD1NamespaceParent
	legacy         *types.NativeDefaultLegacyObservationBinding
	documentStamp  string
	freshAttempts  uint64
	releasedActive bool
	releasedTok    *types.NativeEnabledReleasedToken
	walkTenant     uint64
	origCtx        context.Context
	firstFailure   *nativeEnabledDiagnosticError
	frameOutput    *documentReadOutput
	grantSink      *nativeEnabledGrantSink
}

// Temporary bounded failure diagnostics for the private acceptance control.
// This value contains scalars and the original error only, never a handle,
// context, payload, credential, callback or resource-owner reference.
type nativeEnabledDiagnosticError struct {
	cause                                                        error
	stage, branch                                                uint8
	phase                                                        nativeA0Phase
	config, configPool, statementPool, statementDB, frameContext bool
	queries, driver, rows                                        uint64
	role                                                         NativeWikiNamespaceA0Role
	loadIndex, loadLen                                           uint16
	stepKind                                                     types.NativeEnabledStep
	hasCall, readActive, readAttempted, finishing, callFinished  bool
	hasIdentity, hasLoad, hasScan, hasAfterQuery                 bool
	hasIssue, hasCompletion                                      bool
	scanAfterQuery, hookEntered, hookExited, hookDBSet           bool
	ctxIsCall, configIsSnapshot, stmtIsSnapshot                  bool
	callCtx, callKey, dbIsSnapshot, snapshotReady                bool
	ctxLive, poisoned                                            bool
	snapView, sSnap, sCfg, sStmtCtx, sDBCfg, sDBCtx, sStmtDB     bool
	sStmtPool, sConnPool, sCtxOK, sCtxKey, sNotFin, sPhase       bool
	poisonMask                                                   uint32
	firstSite                                                    uint8
	firstClass                                                   uint32
	firstRole                                                    uint8
	firstLoadIndex, firstLoadLen                                 uint16
	firstStep                                                    uint8
	firstHasCall, firstRead, firstReadTry, firstFin              bool
	firstIdentity, firstLoad, firstScan                          bool
	firstAfterQuery, firstIssue, firstComp                       bool
	firstQueries, firstDriver, firstRows                         uint64
}

func (e *nativeEnabledDiagnosticError) Error() string {
	return fmt.Sprintf("enabled diagnostic stage=%d branch=%d phase=%d config=%t configPool=%t statementPool=%t statementDB=%t frameContext=%t ledger=%d driver=%d Rows=%d role=%d load=%d/%d step=%d call=%t read=%t readTry=%t fin=%t fin2=%t identity=%t loadW=%t scan=%t afterQuery=%t issue=%t completion=%t scanAQ=%t hookIn=%t hookOut=%t hookDB=%t ctxCall=%t cfgSnap=%t stmtSnap=%t callCtx=%t callKey=%t dbSnap=%t snapReady=%t ctxLive=%t poison=%t snapView=%t ss=%t sc=%t ssc=%t sdc=%t sdx=%t sdb=%t sdp=%t scp=%t sck=%t skk=%t sf=%t sph=%t pm=%#x firstSite=%d firstClass=%#x firstRole=%d firstLoad=%d/%d firstStep=%d firstHasCall=%t firstRead=%t firstReadTry=%t firstFin=%t firstIdentity=%t firstLoadW=%t firstScan=%t firstAQ=%t firstIssue=%t firstComp=%t firstLedger=%d firstDriver=%d firstRows=%d: %v", e.stage, e.branch, e.phase, e.config, e.configPool, e.statementPool, e.statementDB, e.frameContext, e.queries, e.driver, e.rows, e.role, e.loadIndex, e.loadLen, e.stepKind, e.hasCall, e.readActive, e.readAttempted, e.finishing, e.callFinished, e.hasIdentity, e.hasLoad, e.hasScan, e.hasAfterQuery, e.hasIssue, e.hasCompletion, e.scanAfterQuery, e.hookEntered, e.hookExited, e.hookDBSet, e.ctxIsCall, e.configIsSnapshot, e.stmtIsSnapshot, e.callCtx, e.callKey, e.dbIsSnapshot, e.snapshotReady, e.ctxLive, e.poisoned, e.snapView, e.sSnap, e.sCfg, e.sStmtCtx, e.sDBCfg, e.sDBCtx, e.sStmtDB, e.sStmtPool, e.sConnPool, e.sCtxOK, e.sCtxKey, e.sNotFin, e.sPhase, e.poisonMask, e.firstSite, e.firstClass, e.firstRole, e.firstLoadIndex, e.firstLoadLen, e.firstStep, e.firstHasCall, e.firstRead, e.firstReadTry, e.firstFin, e.firstIdentity, e.firstLoad, e.firstScan, e.firstAfterQuery, e.firstIssue, e.firstComp, e.firstQueries, e.firstDriver, e.firstRows, e.cause)
}

// Fixed sentinel membership of the already-recorded sticky poison. It is a
// bit mask only; no error text, handle or payload leaves this check.
func nativeEnabledPoisonMask(err error) uint32 {
	if err == nil {
		return 0
	}
	var mask uint32
	parts := []struct {
		err error
		bit uint32
	}{
		{ErrForbidden, 1 << 0},
		{types.ErrNativeWikiNamespaceD1, 1 << 1},
		{ErrNativeWikiNamespaceUnsupportedTerminal, 1 << 2},
		{ErrNativeWikiNamespaceUnsupportedProfile, 1 << 3},
		{ErrNativeWikiNamespaceExpired, 1 << 4},
		{ErrNativeWikiNamespaceBusy, 1 << 5},
		{ErrNativeWikiNamespaceReleaseUnconfirmed, 1 << 6},
		{&types.WikiMetadataReadBudgetError{}, 1 << 7},
		{context.Canceled, 1 << 8},
		{types.ErrNativeWikiNamespaceN, 1 << 9},
		{types.ErrLegacySourceRestricted, 1 << 10},
		{types.ErrPrivateKnowledgeBase, 1 << 11},
		{types.ErrAssetNotVisible, 1 << 12},
		{types.ErrAssetTaskSuperseded, 1 << 13},
		{ErrNativeWikiNamespacePanic, 1 << 14},
		{ErrNativeWikiNamespaceNilContext, 1 << 15},
	}
	for _, part := range parts {
		if errors.Is(err, part.err) {
			mask |= part.bit
		}
	}
	return mask
}
func (e *nativeEnabledDiagnosticError) Unwrap() error { return e.cause }
func (op *nativeEnabledDocumentOperation) diagnose(stage, branch uint8, db *gorm.DB, cause error) error {
	if op == nil || op.owner == nil || cause == nil {
		return cause
	}
	s := op.owner.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if op.firstFailure == nil {
		e := &nativeEnabledDiagnosticError{cause: cause, stage: stage, branch: branch, phase: s.phase, queries: op.ledger.queries, driver: op.ledger.actualDriverQueries, rows: op.ledger.registeredRows}
		if db != nil && db.Config != nil && db.Statement != nil {
			p := op.owner.frame.Statement.ConnPool
			e.config = db.Config == op.owner.provenance.frameConfig
			e.configPool = db.ConnPool == p
			e.statementPool = db.Statement.ConnPool == p
			e.statementDB = db.Statement.DB == db
			e.frameContext = db.Statement.Context == s.ctx
		}
		if c := s.current; c != nil && c.n != nil {
			e.hasCall, e.role, e.finishing, e.callFinished = true, c.role, c.finishing, c.finished
			e.callKey = c.ctx != nil && c.ctx.Value(nativeA0CallKey{}) == c
			e.ctxLive = c.ctx != nil && c.ctx.Err() == nil
			if db != nil && db.Statement != nil {
				e.callCtx = db.Statement.Context == c.ctx
			}
			c.n.scalarDiagnosticLocked(db, e)
			if p, ok := op.owner.frame.Statement.ConnPool.(*nativeA0Pool); ok && p != nil {
				e.snapView = p.enabledSnapshotViewLocked(c, db)
				if load := c.n.enabledLoad; load != nil {
					e.sSnap = load.snapshot != nil
					e.sCfg = load.config != nil && load.snapshot != nil && load.snapshot.Config == load.config
					e.sStmtCtx = load.snapshot != nil && load.snapshot.Statement != nil && load.snapshot.Statement.Context == c.ctx
					e.sDBCfg = db != nil && load.config != nil && db.Config == load.config
					e.sDBCtx = db != nil && db.Statement != nil && db.Statement.Context == c.ctx
					e.sStmtDB = db != nil && db.Statement != nil && db.Statement.DB == db
					e.sStmtPool = db != nil && db.Statement != nil && db.Statement.ConnPool == p
					e.sConnPool = db != nil && db.ConnPool == p
					e.sCtxOK = c.ctx != nil && c.ctx.Err() == nil
					e.sCtxKey = c.ctx != nil && c.ctx.Value(nativeA0CallKey{}) == c
					e.sNotFin = !c.finished && !c.finishing
					e.sPhase = s.phase == nativeA0Active && s.poison == nil
				}
			}
		}
		e.poisoned = s.poison != nil
		e.poisonMask = nativeEnabledPoisonMask(s.poison)
		e.firstSite, e.firstClass, e.firstRole = s.poisonSite, s.poisonClass, s.poisonCallRole
		e.firstLoadIndex, e.firstLoadLen, e.firstStep = s.poisonLoadIndex, s.poisonLoadLen, s.poisonStep
		e.firstHasCall, e.firstRead, e.firstReadTry, e.firstFin = s.poisonHasCall, s.poisonRead, s.poisonReadTry, s.poisonFin
		e.firstIdentity, e.firstLoad, e.firstScan = s.poisonIdentity, s.poisonLoad, s.poisonScan
		e.firstAfterQuery, e.firstIssue, e.firstComp = s.poisonAfterQuery, s.poisonIssue, s.poisonComp
		e.firstQueries, e.firstDriver, e.firstRows = s.poisonQueries, s.poisonDriver, s.poisonRows
		op.firstFailure = e
	}
	return op.firstFailure
}

// Bounded scalar snapshot of the active call at the first failure time. No
// handles, SQL arguments, payloads or credentials leave this method.
func (n *nativeDefaultNamespaceCall) scalarDiagnosticLocked(db *gorm.DB, e *nativeEnabledDiagnosticError) {
	e.readActive, e.readAttempted = n.read != nil, n.read != nil && n.read.attempted
	if s := n.enabledLoad; s != nil {
		e.hasLoad, e.loadIndex, e.loadLen = true, uint16(s.index), uint16(len(s.sequence))
		e.dbIsSnapshot = s.snapshot != nil && s.snapshot == db
		e.snapshotReady = s.snapshot != nil && s.config != nil && s.snapshot.Config == s.config && s.snapshot.Statement != nil
		if db != nil && db.Config != nil && db.Statement != nil {
			e.configIsSnapshot = s.config != nil && db.Config == s.config
			e.stmtIsSnapshot = s.snapshot != nil && s.snapshot.Statement != nil && db.Statement == s.snapshot.Statement
			e.ctxIsCall = s.snapshot != nil && db.Statement.Context == s.snapshot.Statement.Context
		}
	}
	if t := n.enabledStep; t != nil {
		e.stepKind = t.kind
	}
	e.hasIdentity, e.hasScan, e.hasAfterQuery = n.enabledIdentity != nil, n.enabledD1Scan != nil, n.enabledD1AfterQuery != nil
	e.hasIssue, e.hasCompletion = n.enabledD1Issue != nil, n.enabledCompletion != nil
	if scan := n.enabledD1Scan; scan != nil {
		e.scanAfterQuery, e.hookEntered, e.hookExited, e.hookDBSet = scan.afterQuery, scan.hookEntered, scan.hookExited, scan.hookDB != nil
	}
}

type nativeEnabledIdentityConsumer struct {
	headerClosed           bool
	headerCount            uint8
	count, tenant, kbBytes uint64
}

type nativeEnabledCompletionView struct {
	db      *gorm.DB
	config  *gorm.Config
	ctx     context.Context
	stage   uint8
	headers uint8
}

type nativeEnabledD1IssuedTerminal struct {
	db       *gorm.DB
	config   *gorm.Config
	ctx      context.Context
	kind     types.NativeWikiNamespaceD1Kind
	terminal types.NativeWikiNamespaceD1Terminal
}

// Pure selection authenticates the actual privately held frame and issued
// current context. Equivalent Session objects are never original frames.
func (p *nativeA0Pool) NativeEnabledD1Selected(frame *gorm.DB, ctx context.Context) error {
	if p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || p.state == nil || ctx == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	op := p.provenance.n.enabled
	if op.owner == nil || frame == nil || frame.Statement == nil || frame.Statement.ConnPool != p || frame.ConnPool != p {
		return types.ErrNativeWikiNamespaceD1
	}
	hookFrame := false
	snapshotFrame := false
	if frame == op.owner.frame {
		if frame.Config != p.provenance.frameConfig || frame.Statement.DB != frame || frame.Statement.Context != p.state.ctx {
			return types.ErrNativeWikiNamespaceD1
		}
	} else {
		// Enabled-only causal-hook exception: the exact GORM hook tx produced
		// by the trusted adapter while the single witness is entered, or a
		// GORM derived view sharing that exact hook Config pointer and call
		// context inside the synchronous interval, may issue fixed scalar child
		// terminals below. No ordinary Session clone is admitted.
		if frame.Statement == nil || frame.Config == p.provenance.frameConfig || frame.Config == nil || ctx == nil || ctx.Err() != nil {
			return types.ErrNativeWikiNamespaceD1
		}
		s := p.state
		s.mu.Lock()
		c := s.current
		valid := s.phase == nativeA0Active && s.tx != nil && s.poison == nil && c != nil && c.n != nil && c.ctx == ctx && ctx.Value(nativeA0CallKey{}) == c
		if valid {
			if view, ok := types.NativeEnabledKnowledgeHookOf(frame); ok {
				// The exact GORM hook tx has a copied Config (never the frame or
				// issued-view Config) and shares the exact scan Statement whose
				// DB points to the issued scan view. Only the live witness bound
				// to that hook DB inside the adapter interval admits it.
				valid = view.Frame == op.owner.frame && view.View != nil && frame.Config != view.View.Config && frame.Statement != nil &&
					frame.Statement == view.Statement && frame.Statement.DB == view.View &&
					c.n.enabledD1Scan != nil && c.n.enabledD1Scan.afterQuery && c.n.enabledD1Scan.hookEntered && !c.n.enabledD1Scan.hookExited &&
					c.n.enabledD1Scan.hookDB == frame && p.enabledWitnessHookLocked(c, frame, view)
			} else if c.n.enabledReleased != nil {
				// Enabled released sub-mode: only the exact guard view admitted
				// at the fixed types guard-issuance point for this live call.
				r := c.n.enabledReleased
				snapshotFrame = true
				valid = r.active && r.token != nil && types.NativeEnabledReleasedTokenOf(c.ctx) == r.token &&
					p.enabledReleasedGuardViewAdmitted(c, frame)
			} else {
				snapshotFrame = p.enabledSnapshotViewLocked(c, frame)
				valid = snapshotFrame || frame.Statement.ConnPool == p && frame.ConnPool == p && p.enabledHookDerivedLocked(c, frame)
			}
		}
		s.mu.Unlock()
		if !valid {
			return types.ErrNativeWikiNamespaceD1
		}
		hookFrame = !snapshotFrame
	}
	if err := p.nCheckContext(ctx); err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || s.tx == nil || s.rootBusy || s.poison != nil || c == nil || c.n == nil || c.ctx != ctx || ctx.Err() != nil || c.finishing || c.finished || c.n.enabledIdentity != nil || ctx.Value(nativeA0CallKey{}) != c {
		return errors.Join(s.poison, ctx.Err(), types.ErrNativeWikiNamespaceD1)
	}
	if hookFrame && (c.n.enabledD1Scan == nil || !c.n.enabledD1Scan.afterQuery || c.n.enabledD1Scan.hookDB != frame) {
		return types.ErrNativeWikiNamespaceD1
	}
	return nil
}

func nativeEnabledHookChildKind(kind types.NativeWikiNamespaceD1Kind) bool {
	switch kind {
	case types.NativeWikiNamespaceD1AssetVersion, types.NativeWikiNamespaceD1PrivateOwner, types.NativeWikiNamespaceD1ManagedTenant, types.NativeWikiNamespaceD1SourceHandoff, types.NativeWikiNamespaceD1ObservedAssetVersions:
		return true
	}
	return false
}

func nativeEnabledD1KindAllowed(c *NativeWikiNamespaceA0Call, kind types.NativeWikiNamespaceD1Kind) bool {
	n := c.n
	if n == nil || n.read == nil {
		return false
	}
	if n.enabledReleased != nil {
		// Closed enabled released mapping: only the typed terminal whose read
		// kind is currently armed in the released call's fixed sequence.
		switch kind {
		case types.NativeWikiNamespaceD1PrivateOwner:
			return n.read.kind == types.NativeWikiNamespaceNOwnerSQL
		case types.NativeWikiNamespaceD1AssetVersion:
			return n.read.kind == types.NativeWikiNamespaceNAssetSQL
		case types.NativeWikiNamespaceD1ManagedTenant:
			return n.read.kind == types.NativeWikiNamespaceNTenantSQL
		case types.NativeWikiNamespaceD1SourceHandoff:
			return n.read.kind == types.NativeWikiNamespaceNHandoffSQL
		case types.NativeWikiNamespaceD1ObservedAssetVersions:
			return n.released == types.NativeWikiNamespaceD1ReleasedAssets && n.read.kind == 0
		}
		return false
	}
	switch kind {
	case types.NativeWikiNamespaceD1MemberGet:
		return c.role == NativeWikiNamespaceA0Members && n.read.kind == 0
	case types.NativeWikiNamespaceD1KnowledgeBase, types.NativeWikiNamespaceD1KnowledgeBaseClock, types.NativeWikiNamespaceD1KnowledgeBaseAddition:
		return c.role == NativeWikiNamespaceKBs && n.read.kind == 0
	case types.NativeWikiNamespaceD1Document:
		return c.role == NativeWikiNamespaceDocuments && n.read.kind == 0
	case types.NativeWikiNamespaceD1PrivateOwner:
		return n.read.kind == types.NativeWikiNamespaceNOwnerSQL
	case types.NativeWikiNamespaceD1AssetVersion:
		return c.role == NativeWikiNamespaceDocuments && n.read.kind == types.NativeWikiNamespaceNAssetSQL
	case types.NativeWikiNamespaceD1ManagedTenant:
		return n.read.kind == types.NativeWikiNamespaceNTenantSQL
	case types.NativeWikiNamespaceD1SourceHandoff:
		return n.read.kind == types.NativeWikiNamespaceNHandoffSQL
	}
	return false
}

// One closed concrete types constructor issues a token. Subsequent calls are
// pure token authentication before its four existing terminal transitions.
func (p *nativeA0Pool) NativeEnabledD1Issue(frame, view *gorm.DB, ctx context.Context, kind types.NativeWikiNamespaceD1Kind, terminal types.NativeWikiNamespaceD1Terminal) error {
	if err := p.NativeEnabledD1Selected(frame, ctx); err != nil {
		return p.nPoison(err)
	}
	hookSelf := false
	if view != nil && view.Statement != nil {
		if hookView, hookOK := types.NativeEnabledKnowledgeHookOf(view); hookOK && hookView.View != nil && hookView.Frame != view && view.Statement.DB == hookView.View && view.Statement == hookView.Statement && view != hookView.View {
			hookSelf = true
		}
	}
	if view == nil || view.Config == nil || view.Statement == nil || view.Statement.Context != ctx || view.Statement.ConnPool != p || view.ConnPool != p || view.Statement.DB != view && !hookSelf {
		return p.nPoison(types.ErrNativeWikiNamespaceD1)
	}
	s := p.state
	s.mu.Lock()
	c := s.current
	fail := func() error {
		s.poison = s.poisonJoin(15, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	if c == nil || c.n == nil || c.ctx != ctx {
		return fail()
	}
	n := c.n
	if types.CheckNativeEnabledD1ConcreteTerminal(terminal, frame, view, ctx, kind, false) {
		match := func(pin *nativeEnabledD1IssuedTerminal) bool {
			return pin != nil && pin.terminal == terminal && pin.db == view && pin.config == view.Config && pin.ctx == ctx && pin.kind == kind
		}
		valid := match(n.enabledD1Issue)
		for _, t := range n.d1 {
			valid = valid || match(t.enabled)
		}
		if !valid {
			return fail()
		}
		s.mu.Unlock()
		return nil
	}
	if !types.CheckNativeEnabledD1ConcreteTerminal(terminal, frame, view, ctx, kind, true) || n.enabledD1Issue != nil || n.read == nil || n.read.attempted || s.driverInFlight != 0 || len(n.d1) >= 4 {
		return fail()
	}
	if c.n.enabledReleased != nil {
		r := c.n.enabledReleased
		if !r.active || r.token == nil || types.NativeEnabledReleasedTokenOf(c.ctx) != r.token || !p.enabledReleasedGuardViewAdmitted(c, frame) ||
			(frame.Statement.Context != c.ctx && frame.Statement.Context != r.ctx) {
			return fail()
		}
	} else if owner := p.provenance.n.enabled.owner; owner == nil || frame != owner.frame {
		if p.enabledSnapshotViewLocked(c, frame) {
			// Only the original snapshot's private-KB guard may issue a D1
			// child. Its exact read kind is checked again below.
			if kind != types.NativeWikiNamespaceD1PrivateOwner {
				return fail()
			}
		} else {
			// Only the fixed scalar child kinds may be issued from the exact
			// causal hook tx while the parent scan remains armed and unanswered.
			if !nativeEnabledHookChildKind(kind) || n.enabledD1Scan == nil || !n.enabledD1Scan.afterQuery || n.enabledD1Scan.hookDB != frame || !n.enabledD1Scan.hookEntered || n.enabledD1Scan.hookExited || frame.Statement != n.enabledD1Scan.statement || view != frame || view.Statement != n.enabledD1Scan.statement || view.Statement.Context != ctx || view.Statement.ConnPool != p {
				return fail()
			}
		}
	}
	if !nativeEnabledD1KindAllowed(c, kind) {
		return fail()
	}
	if len(n.d1) > 0 {
		t := n.d1[len(n.d1)-1]
		if !t.material && t.kind == kind {
			return fail()
		}
	}
	if err := p.provenance.n.d1.reserveEncoded(512); err != nil {
		s.poison = s.poisonJoin(15, err)
		s.mu.Unlock()
		return err
	}
	n.enabledD1Issue = &nativeEnabledD1IssuedTerminal{db: view, config: view.Config, ctx: ctx, kind: kind, terminal: terminal}
	s.mu.Unlock()
	return nil
}

// Only these two fixed access-private creation sites issue completion views.
// The view never leaves its synchronous terminal, and a new Session with an
// equivalent Config is not enrolled by this pin.
func (p *nativeA0Pool) enabledIdentityCompletionView(frame *gorm.DB, ctx context.Context, stage uint8) (*gorm.DB, *NativeWikiNamespaceA0Call, error) {
	if p == nil || p.state == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil || frame != p.provenance.n.enabled.owner.frame || frame.Config != p.provenance.frameConfig || ctx == nil {
		return nil, nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	view := frame.Session(&gorm.Session{NewDB: true, Context: ctx})
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.current
	if s.phase != nativeA0Active || s.poison != nil || s.tx == nil || s.rootBusy || s.driverInFlight != 0 || c == nil || c.n == nil || c.ctx != ctx || ctx.Err() != nil || c.finished || c.finishing || c.n.enabledCompletion != nil || c.n.enabledIdentity == nil || view.Statement.ConnPool != p || view.ConnPool != p || view.Statement.DB != view {
		return nil, nil, errors.Join(s.poison, ctx.Err(), ErrNativeWikiNamespaceUnsupportedProfile)
	}
	i := c.n.enabledIdentity
	if stage == 1 && (i.headerClosed || i.headerCount > 1) || stage == 2 && !i.headerClosed || stage != 1 && stage != 2 {
		return nil, nil, ErrNativeWikiNamespaceUnsupportedTerminal
	}
	c.n.enabledCompletion = &nativeEnabledCompletionView{db: view, config: view.Config, ctx: ctx, stage: stage, headers: i.headerCount}
	return view, c, nil
}

func (p *nativeA0Pool) clearEnabledIdentityCompletion(c *NativeWikiNamespaceA0Call, view *gorm.DB) {
	p.state.mu.Lock()
	defer p.state.mu.Unlock()
	if c != nil && c.n != nil && c.n.enabledCompletion != nil && c.n.enabledCompletion.db == view {
		c.n.enabledCompletion = nil
	}
}

// A load belongs to one fixed issued repository facade. Its recipe is selected
// by that facade's nominal factory, never supplied by a query or context marker.
type nativeEnabledLoadCall struct {
	sequence      []types.NativeEnabledStep
	index         int
	published     bool
	snapshot      *gorm.DB
	config        *gorm.Config
	account       *gorm.DB
	accountConfig *gorm.Config
	key           *gorm.DB
	keyConfig     *gorm.Config
}

// The Key facade issues one exact context-bound view for its three fixed
// scope steps. Only that issued view and its GORM query clones share this
// Config pointer; an equivalent WithContext copy is not enrolled.
func (p *nativeA0Pool) enabledKeyViewLocked(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if c == nil || c.n == nil || c.n.enabledLoad == nil || c.finished || c.finishing || db == nil || db.Statement == nil {
		return false
	}
	load := c.n.enabledLoad
	return load.key != nil && load.keyConfig != nil && load.key.Config == load.keyConfig &&
		load.key.Statement != nil && load.key.Statement.DB == load.key &&
		load.key.Statement.Context == c.ctx && load.snapshot == nil && load.config == nil &&
		load.account == nil && load.accountConfig == nil &&
		len(load.sequence) == 3 && load.sequence[0] == types.NativeEnabledKeyMode &&
		load.sequence[1] == types.NativeEnabledKeyParent && load.sequence[2] == types.NativeEnabledKeyChildren &&
		load.index >= 0 && load.index < len(load.sequence) &&
		(c.n.enabledStep == nil || c.n.enabledStep.kind == load.sequence[load.index]) &&
		db.Config == load.keyConfig && db.Statement.Context == c.ctx && db.Statement.DB == db &&
		db.Statement.ConnPool == p && db.ConnPool == p && c.ctx != nil && c.ctx.Err() == nil &&
		c.ctx.Value(nativeA0CallKey{}) == c
}

// The account facade issues one exact context-bound view for its single
// account step. Only that issued view and its GORM query clones share this
// Config pointer; an equivalent WithContext copy is not enrolled.
func (p *nativeA0Pool) enabledAccountViewLocked(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if c == nil || c.n == nil || c.n.enabledLoad == nil || c.finished || c.finishing || db == nil || db.Statement == nil {
		return false
	}
	load := c.n.enabledLoad
	return load.account != nil && load.accountConfig != nil && load.account.Config == load.accountConfig &&
		load.account.Statement != nil && load.account.Statement.DB == load.account &&
		load.account.Statement.Context == c.ctx && load.snapshot == nil && load.config == nil &&
		len(load.sequence) == 1 && load.sequence[0] == types.NativeEnabledAccount && load.index == 0 &&
		(c.n.enabledStep == nil || c.n.enabledStep.kind == types.NativeEnabledAccount) &&
		db.Config == load.accountConfig && db.Statement.Context == c.ctx && db.Statement.DB == db &&
		db.Statement.ConnPool == p && db.ConnPool == p && c.ctx != nil && c.ctx.Err() == nil &&
		c.ctx.Value(nativeA0CallKey{}) == c
}

// The private snapshot factory issues one Config domain for its fixed read
// core. Query chaining retains this pointer; an equivalent Session copies it
// and is not enrolled. No handle is returned by this check or stored globally.
func (p *nativeA0Pool) enabledSnapshotViewLocked(c *NativeWikiNamespaceA0Call, db *gorm.DB) bool {
	if c == nil || c.n == nil || c.n.enabledLoad == nil || c.finished || c.finishing || db == nil || db.Statement == nil {
		return false
	}
	load := c.n.enabledLoad
	return load.snapshot != nil && load.config != nil && load.snapshot.Config == load.config &&
		load.snapshot.Statement != nil && load.snapshot.Statement.DB == load.snapshot &&
		load.snapshot.Statement.Context == c.ctx &&
		db.Config == load.config && db.Statement.Context == c.ctx && db.Statement.DB == db &&
		db.Statement.ConnPool == p && db.ConnPool == p && c.ctx != nil && c.ctx.Err() == nil &&
		c.ctx.Value(nativeA0CallKey{}) == c
}

type nativeEnabledStepState struct {
	kind                   types.NativeEnabledStep
	header                 types.NativeEnabledHeader
	config                 *gorm.Config
	headers                uint8
	headerClosed, material bool
}

// The only snapshot entry is the exact factory-issued policy-store reader.
// Caller arguments must match the persisted identity already consumed on this
// frame; neither a document ID nor a pool marker substitutes for that check.
func BeginNativeEnabledSnapshot(frame, snapshot *gorm.DB, ctx context.Context, reader any, user string, key uint64, kb string, published bool) (*NativeWikiNamespaceA0Call, error) {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	op := p.provenance.n.enabled
	if frame != op.owner.frame || frame.Config != p.provenance.frameConfig || snapshot == nil || snapshot == frame ||
		snapshot.Config == nil || snapshot.Config == frame.Config || snapshot.Statement == nil || snapshot.Statement == frame.Statement ||
		snapshot.Statement.DB != snapshot || snapshot.Statement.Context != ctx || snapshot.Statement.ConnPool != p || snapshot.ConnPool != p ||
		snapshot.Callback() != frame.Callback() || snapshot.DryRun || snapshot.PrepareStmt || snapshot.Statement.SkipHooks ||
		snapshot.Statement.SQL.Len() != 0 || len(snapshot.Statement.Clauses) != 0 {
		return nil, p.nPoison(ErrNativeWikiNamespaceUnsupportedProfile)
	}
	if reader != op.reads.Identity.Active[0] || !nativeEnabledNamedPointer(reader, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledPolicyStore") ||
		user != types.CallerFromContext(op.base).UserID || op.persisted.Count != 1 || kb != op.persisted.KB {
		return nil, p.nPoison(ErrForbidden)
	}
	wantKey := uint64(0)
	if credential, present := types.TenantAPIKeyScopeFromContext(op.base); present {
		wantKey = credential.KeyID
	}
	if key != wantKey {
		return nil, p.nPoison(ErrForbidden)
	}
	if err := p.nCheckContext(ctx); err != nil {
		return nil, p.nPoison(err)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Value(nativeA0FrameKey{}) != s.identity || ctx.Value(nativeA0CallKey{}) != nil || s.phase != nativeA0Active || s.current != nil || s.rootBusy || s.namespaceUses != 0 || s.driverInFlight != 0 || s.tx == nil || s.poison != nil {
		return nil, errors.Join(s.poison, ErrNativeWikiNamespaceBusy)
	}
	if err := op.ledger.reserveEncoded(2048); err != nil {
		s.poison = s.poisonJoin(16, err)
		return nil, err
	}
	sequence := []types.NativeEnabledStep{types.NativeEnabledUserActive}
	if key != 0 {
		sequence = append(sequence, types.NativeEnabledCredential)
	}
	sequence = append(sequence, types.NativeEnabledSnapshotAnchor, types.NativeEnabledSpacePolicy, types.NativeEnabledKBPolicy, types.NativeEnabledSpaceVersion, types.NativeEnabledKBVersion, types.NativeEnabledKBVersionChildren, types.NativeEnabledSnapshotDocuments, types.NativeEnabledEpochCoverage, types.NativeEnabledSnapshotPolicies, types.NativeEnabledSnapshotDocumentRows, types.NativeEnabledSnapshotEpochs)
	if !published {
		sequence = append(sequence, types.NativeEnabledCanonicalChunks)
	}
	child, cancel := context.WithCancel(ctx)
	c := &NativeWikiNamespaceA0Call{state: s, identity: s.identity, role: NativeWikiNamespaceKBs, cancel: cancel,
		n: &nativeDefaultNamespaceCall{kb: kb, tenant: op.persisted.Tenant, entered: true, queryCap: 64,
			sequence:    []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL},
			enabledLoad: &nativeEnabledLoadCall{sequence: sequence, published: published, snapshot: snapshot, config: snapshot.Config}}}
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	snapshot.Statement.Context = c.ctx
	s.current = c
	return c, nil
}

func BeginNativeEnabledModel(frame *gorm.DB, ctx context.Context, reader any, role NativeWikiNamespaceA0Role, id string) (*NativeWikiNamespaceA0Call, error) {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	op := p.provenance.n.enabled
	slot, name := 2, "nativeEnabledDocumentRows"
	switch role {
	case NativeWikiNamespaceDocuments:
		if id != op.id {
			return nil, p.nPoison(ErrForbidden)
		}
	case NativeWikiNamespaceA0Members:
		slot, name = 3, "nativeEnabledMemberRead"
		if id != types.CallerFromContext(op.base).UserID {
			return nil, p.nPoison(ErrForbidden)
		}
	case NativeWikiNamespaceKBs:
		slot, name = 4, "nativeEnabledKBRead"
		if id != op.persisted.KB {
			return nil, p.nPoison(ErrForbidden)
		}
	default:
		return nil, p.nPoison(ErrForbidden)
	}
	if reader != op.reads.Identity.Active[slot] || !nativeEnabledNamedPointer(reader, "github.com/Tencent/WeKnora/internal/application/repository", name) || op.persisted.Count != 1 {
		return nil, p.nPoison(ErrForbidden)
	}
	if err := p.nCheckContext(ctx); err != nil {
		return nil, p.nPoison(err)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Value(nativeA0FrameKey{}) != s.identity || ctx.Value(nativeA0CallKey{}) != nil || s.phase != nativeA0Active || s.current != nil || s.rootBusy || s.namespaceUses != 0 || s.driverInFlight != 0 || s.tx == nil || s.poison != nil {
		return nil, errors.Join(s.poison, ErrNativeWikiNamespaceBusy)
	}
	if err := op.ledger.reserveEncoded(2048); err != nil {
		s.poison = s.poisonJoin(17, err)
		return nil, err
	}
	n := &nativeDefaultNamespaceCall{id: id, kb: op.persisted.KB, tenant: op.persisted.Tenant, queryCap: 32, read: &nativeDefaultNamespaceRead{}}
	if role == NativeWikiNamespaceDocuments {
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNAssetSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNRevocationSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNHandoffSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
	}
	if role == NativeWikiNamespaceKBs {
		n.id = ""
		n.sequence = []types.NativeWikiNamespaceNSQL{types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNEvaluationSQL, types.NativeWikiNamespaceNOwnerSQL, types.NativeWikiNamespaceNClassificationSQL, types.NativeWikiNamespaceNTenantSQL, types.NativeWikiNamespaceNDeniedSQL}
	}
	child, cancel := context.WithCancel(ctx)
	c := &NativeWikiNamespaceA0Call{state: s, identity: s.identity, role: role, cancel: cancel, n: n}
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	s.current = c
	return c, nil
}

func nativeEnabledStepColumns(kind types.NativeEnabledStep) uint64 {
	switch kind {
	case types.NativeEnabledUserActive, types.NativeEnabledKeyMode, types.NativeEnabledAccount, types.NativeEnabledEpochCoverage:
		return 1
	case types.NativeEnabledCredential, types.NativeEnabledSnapshotDocuments, types.NativeEnabledKeyChildren:
		return 7
	case types.NativeEnabledSnapshotAnchor, types.NativeEnabledKeyParent, types.NativeEnabledSnapshotDocumentRows:
		return 4
	case types.NativeEnabledSpacePolicy, types.NativeEnabledKBPolicy:
		return 13
	case types.NativeEnabledSnapshotPolicies:
		return 14
	case types.NativeEnabledSpaceVersion, types.NativeEnabledKBVersionChildren:
		return 2
	case types.NativeEnabledKBVersion, types.NativeEnabledSnapshotEpochs:
		return 3
	case types.NativeEnabledCanonicalChunks, types.NativeEnabledSubjectGrant:
		return 6
	}
	return 0
}

// Only a load already issued by the owner can start a fixed step. Incomplete
// factories cannot manufacture a load by calling these terminal methods.
func (p *nativeA0Pool) NativeEnabledStepBegin(db *gorm.DB, kind types.NativeEnabledStep) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	n := c.n
	if p.provenance.n.enabled == nil || n.enabledLoad == nil || nativeEnabledStepColumns(kind) == 0 ||
		len(n.stack) != 0 || len(n.records) != 0 || s.driverInFlight != 0 {
		s.mu.Unlock()
		return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	t := n.enabledStep
	if t != nil {
		if t.kind != kind || t.config != db.Config || t.headers != 1 || t.header.Count != 0 || t.headerClosed || t.material || n.read == nil || !n.read.done {
			s.mu.Unlock()
			return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
		}
	} else {
		load := n.enabledLoad
		if load.index >= len(load.sequence) || load.sequence[load.index] != kind || n.read != nil && !n.read.done {
			s.mu.Unlock()
			return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
		}
		t = &nativeEnabledStepState{kind: kind, config: db.Config}
		if kind == types.NativeEnabledEpochCoverage || kind == types.NativeEnabledAccount {
			t.header = types.NativeEnabledHeader{Count: 1, MaxRowBytes: 8, TotalBytes: 8}
			t.headerClosed, t.material = true, true
		}
		n.enabledStep = t
	}
	if err = p.provenance.n.d1.reserve(1024+4*(64+8), 1); err == nil {
		err = p.provenance.n.d1.reserveEncoded(1024)
	}
	if err == nil {
		n.read = &nativeDefaultNamespaceRead{}
	}
	s.mu.Unlock()
	return p.nPoison(err)
}

func (p *nativeA0Pool) NativeEnabledStepHeaderDone(db *gorm.DB, kind types.NativeEnabledStep, header types.NativeEnabledHeader, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	t := c.n.enabledStep
	valid := t != nil && t.kind == kind && t.config == db.Config && !t.headerClosed && !t.material && t.headers < 2
	s.mu.Unlock()
	if !valid {
		return p.nPoison(errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal))
	}
	if err = p.nConsume(db, 0, cause); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if header.Invalid != 0 || header.Count > 4096 || header.MaxRowBytes > 16<<20 || header.TotalBytes > 16<<20 ||
		header.Count == 0 && (header.MaxRowBytes != 0 || header.TotalBytes != 0) ||
		header.Count != 0 && (header.TotalBytes < header.MaxRowBytes || header.MaxRowBytes == 0) ||
		t.headers == 1 && header.Count != 0 {
		s.poison = s.poisonJoin(18, ErrNativeWikiNamespaceUnsupportedTerminal)
		return s.poison
	}
	columns := nativeEnabledStepColumns(kind)
	// The header measures payload bytes; per-cell/row overhead is charged
	// separately before any model/string/JSON hydration.
	raw := header.TotalBytes + header.Count*(64*columns+64) + 1024
	if err = p.provenance.n.d1.reserve(raw, header.Count); err == nil {
		err = p.provenance.n.d1.reserveEncoded(4*raw + 1024)
	}
	if err != nil {
		s.poison = s.poisonJoin(18, err)
		return err
	}
	t.header, t.headers = header, t.headers+1
	t.headerClosed = header.Count != 0 || t.headers == 2
	return nil
}

func (p *nativeA0Pool) NativeEnabledStepMaterialBegin(db *gorm.DB, kind types.NativeEnabledStep) error {
	c, err := p.nCall(db)
	if err != nil {
		return err
	}
	s := p.state
	s.mu.Lock()
	t := c.n.enabledStep
	if t == nil || t.kind != kind || t.config != db.Config || !t.headerClosed || t.material || c.n.read == nil || !c.n.read.done || s.driverInFlight != 0 {
		s.mu.Unlock()
		return p.nPoison(ErrNativeWikiNamespaceUnsupportedTerminal)
	}
	t.material = true
	c.n.read = &nativeDefaultNamespaceRead{}
	s.mu.Unlock()
	return nil
}

func (p *nativeA0Pool) NativeEnabledStepMaterialDone(db *gorm.DB, kind types.NativeEnabledStep, count int64, cause error) error {
	c, err := p.nCall(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	s := p.state
	s.mu.Lock()
	t := c.n.enabledStep
	valid := t != nil && t.kind == kind && t.config == db.Config && t.headerClosed && t.material && count >= 0 && uint64(count) == t.header.Count
	emptyFirst := valid && count == 0 && t.headers == 2 && cause == gorm.ErrRecordNotFound
	s.mu.Unlock()
	if !valid {
		return p.nPoison(errors.Join(cause, ErrNativeWikiNamespaceUnsupportedTerminal))
	}
	consumerCause := cause
	if emptyFirst {
		consumerCause = nil
	}
	if err = p.nConsume(db, 0, consumerCause); err != nil {
		return errors.Join(cause, err)
	}
	s.mu.Lock()
	c.n.enabledStep = nil
	c.n.enabledLoad.index++
	c.n.read = nil
	if kind == types.NativeEnabledSnapshotDocuments && count == 0 {
		// The original body still checks real trigger coverage, then returns
		// before policies/versions/chunks when there are no documents.
		c.n.enabledLoad.sequence = c.n.enabledLoad.sequence[:c.n.enabledLoad.index+1]
	}
	s.mu.Unlock()
	return cause
}

func BeginNativeEnabledKeyScope(frame, view *gorm.DB, ctx context.Context, reader any, key, tenant uint64) (*NativeWikiNamespaceA0Call, error) {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	op := p.provenance.n.enabled
	if frame != op.owner.frame || frame.Config != p.provenance.frameConfig || view == nil || view == frame ||
		view.Config == nil || view.Config == frame.Config || view.Statement == nil || view.Statement == frame.Statement ||
		view.Statement.DB != view || view.Statement.Context != ctx || view.Statement.ConnPool != p || view.ConnPool != p ||
		view.Callback() != frame.Callback() || view.DryRun || view.PrepareStmt || view.Statement.SkipHooks ||
		view.Statement.SQL.Len() != 0 || len(view.Statement.Clauses) != 0 {
		return nil, p.nPoison(ErrNativeWikiNamespaceUnsupportedProfile)
	}
	credential, present := types.TenantAPIKeyScopeFromContext(op.base)
	if !present || key != credential.KeyID || tenant != types.CallerFromContext(op.base).TenantID || reader != op.reads.Identity.Active[5] || !nativeEnabledNamedPointer(reader, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledKeyRead") {
		return nil, p.nPoison(ErrForbidden)
	}
	if err := p.nCheckContext(ctx); err != nil {
		return nil, p.nPoison(err)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Value(nativeA0FrameKey{}) != s.identity || ctx.Value(nativeA0CallKey{}) != nil || s.phase != nativeA0Active || s.current != nil || s.rootBusy || s.driverInFlight != 0 || s.namespaceUses != 0 || s.tx == nil || s.poison != nil {
		return nil, errors.Join(s.poison, ErrNativeWikiNamespaceBusy)
	}
	if err := op.ledger.reserveEncoded(2048); err != nil {
		s.poison = s.poisonJoin(19, err)
		return nil, err
	}
	child, cancel := context.WithCancel(ctx)
	c := &NativeWikiNamespaceA0Call{state: s, identity: s.identity, role: NativeWikiNamespaceA0Users, cancel: cancel,
		n: &nativeDefaultNamespaceCall{queryCap: 16, enabledLoad: &nativeEnabledLoadCall{
			sequence: []types.NativeEnabledStep{types.NativeEnabledKeyMode, types.NativeEnabledKeyParent, types.NativeEnabledKeyChildren},
			key:      view, keyConfig: view.Config}}}
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	view.Statement.Context = c.ctx
	s.current = c
	return c, nil
}

func BeginNativeEnabledAccount(frame, view *gorm.DB, ctx context.Context, reader any, user string) (*NativeWikiNamespaceA0Call, error) {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	p, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || p == nil || p.provenance == nil || p.provenance.n == nil || p.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	op := p.provenance.n.enabled
	if frame != op.owner.frame || frame.Config != p.provenance.frameConfig || view == nil || view == frame ||
		view.Config == nil || view.Config == frame.Config || view.Statement == nil || view.Statement == frame.Statement ||
		view.Statement.DB != view || view.Statement.Context != ctx || view.Statement.ConnPool != p || view.ConnPool != p ||
		view.Callback() != frame.Callback() || view.DryRun || view.PrepareStmt || view.Statement.SkipHooks ||
		view.Statement.SQL.Len() != 0 || len(view.Statement.Clauses) != 0 {
		return nil, p.nPoison(ErrNativeWikiNamespaceUnsupportedProfile)
	}
	if reader != op.reads.Identity.Active[6] || !nativeEnabledNamedPointer(reader, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledAccountRead") || user != types.CallerFromContext(op.base).UserID {
		return nil, p.nPoison(ErrForbidden)
	}
	if err := p.nCheckContext(ctx); err != nil {
		return nil, p.nPoison(err)
	}
	s := p.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Value(nativeA0FrameKey{}) != s.identity || ctx.Value(nativeA0CallKey{}) != nil || s.phase != nativeA0Active || s.current != nil || s.driverInFlight != 0 || s.namespaceUses != 0 || s.rootBusy || s.tx == nil || s.poison != nil {
		return nil, errors.Join(s.poison, ErrNativeWikiNamespaceBusy)
	}
	if err := op.ledger.reserveEncoded(2048); err != nil {
		s.poison = s.poisonJoin(20, err)
		return nil, err
	}
	child, cancel := context.WithCancel(ctx)
	c := &NativeWikiNamespaceA0Call{state: s, identity: s.identity, role: NativeWikiNamespaceA0Users, cancel: cancel,
		n: &nativeDefaultNamespaceCall{queryCap: 1, enabledLoad: &nativeEnabledLoadCall{
			sequence: []types.NativeEnabledStep{types.NativeEnabledAccount}, account: view, accountConfig: view.Config}}}
	c.ctx = context.WithValue(child, nativeA0CallKey{}, c)
	view.Statement.Context = c.ctx
	s.current = c
	return c, nil
}

func (op *nativeEnabledDocumentOperation) reserveIdentityBytes(raw, copies uint64) error {
	if op.ledger == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := op.ledger.reserve(raw, 1); err != nil {
		return err
	}
	return op.ledger.reserveEncoded(copies)
}

// One fixed operation, callable only by the exact factory-issued reader.
func BeginNativeEnabledDocumentIdentity(frame *gorm.DB, ctx context.Context, reader any, id string) (*NativeWikiNamespaceA0Call, error) {
	if frame == nil || frame.Statement == nil || ctx == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	pool, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || pool == nil || pool.provenance == nil || pool.provenance.n == nil || pool.provenance.n.enabled == nil {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	op := pool.provenance.n.enabled
	if reader != op.reads.DocumentIdentity || !nativeEnabledNamedPointer(reader, "github.com/Tencent/WeKnora/internal/application/repository", "nativeEnabledDocumentIdentityRead") || id != op.id || len(id) > 256 {
		return nil, pool.nPoison(ErrForbidden)
	}
	if err := pool.nCheckContext(ctx); err != nil {
		return nil, pool.nPoison(err)
	}
	state := pool.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.phase != nativeA0Active || state.current != nil || state.driverInFlight != 0 || state.namespaceUses != 0 || state.rootBusy || state.tx == nil || state.poison != nil || ctx.Value(nativeA0CallKey{}) != nil || ctx != state.ctx {
		state.poison = state.poisonJoin(21, ErrNativeWikiNamespaceBusy)
		return nil, errors.Join(ErrNativeWikiNamespaceBusy, state.poison)
	}
	if err := op.reserveIdentityBytes(1024+4*(64+8), 2048); err != nil {
		state.poison = state.poisonJoin(21, err)
		return nil, err
	}
	child, cancel := context.WithCancel(ctx)
	call := &NativeWikiNamespaceA0Call{state: state, identity: state.identity, role: NativeWikiNamespaceA0Users, cancel: cancel,
		n: &nativeDefaultNamespaceCall{queryCap: 3, read: &nativeDefaultNamespaceRead{}, enabledIdentity: &nativeEnabledIdentityConsumer{}}}
	call.ctx = context.WithValue(child, nativeA0CallKey{}, call)
	state.current = call
	return call, nil
}

func NativeEnabledDocumentIdentityHeaderDone(frame *gorm.DB, ctx context.Context, count, tenant, kbBytes, invalid uint64, cause error) error {
	if frame == nil || frame.Statement == nil {
		return errors.Join(cause, ErrForbidden)
	}
	pool, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok {
		return errors.Join(cause, ErrForbidden)
	}
	view, issued, viewErr := pool.enabledIdentityCompletionView(frame, ctx, 1)
	if viewErr != nil {
		return errors.Join(cause, pool.nPoison(viewErr))
	}
	defer pool.clearEnabledIdentityCompletion(issued, view)
	call, err := pool.nCall(view)
	if err != nil {
		return errors.Join(cause, err)
	}
	if call.n.enabledIdentity == nil || call.n.enabledIdentity.headerClosed || call.n.enabledIdentity.headerCount > 1 {
		return pool.nPoison(ErrForbidden)
	}
	if err = pool.nConsume(view, 0, cause); err != nil {
		return pool.nPoison(err)
	}
	op := pool.provenance.n.enabled
	if call.n.enabledIdentity.headerCount == 1 && count != 0 {
		return pool.nPoison(ErrForbidden)
	}
	if count > 1 || invalid != 0 || count == 1 && (tenant == 0 || tenant != types.CallerFromContext(op.base).TenantID || kbBytes == 0 || kbBytes > 256) || count == 0 && (tenant != 0 || kbBytes != 0) {
		return pool.nPoison(ErrForbidden)
	}
	pool.state.mu.Lock()
	defer pool.state.mu.Unlock()
	consumer := call.n.enabledIdentity
	raw, copies := uint64(1024+64)+kbBytes, 4*kbBytes+256
	if count == 0 && consumer.headerCount == 0 {
		raw, copies = 1024+4*(64+8), 256
	}
	if err = op.reserveIdentityBytes(raw, copies); err != nil {
		pool.state.poison = pool.state.poisonJoin(22, err)
		return err
	}
	consumer.headerCount++
	consumer.headerClosed, consumer.count, consumer.tenant, consumer.kbBytes = count != 0 || consumer.headerCount == 2, count, tenant, kbBytes
	call.n.read = &nativeDefaultNamespaceRead{}
	return nil
}

func NativeEnabledDocumentIdentityMaterialDone(frame *gorm.DB, ctx context.Context, result types.NativeEnabledDocumentIdentity, cause error) error {
	if frame == nil || frame.Statement == nil {
		return errors.Join(cause, ErrForbidden)
	}
	pool, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok {
		return errors.Join(cause, ErrForbidden)
	}
	view, issued, viewErr := pool.enabledIdentityCompletionView(frame, ctx, 2)
	if viewErr != nil {
		return errors.Join(cause, pool.nPoison(viewErr))
	}
	defer pool.clearEnabledIdentityCompletion(issued, view)
	call, err := pool.nCall(view)
	if err != nil {
		return errors.Join(cause, err)
	}
	consumer := call.n.enabledIdentity
	if consumer == nil || !consumer.headerClosed {
		return pool.nPoison(ErrForbidden)
	}
	if err = pool.nConsume(view, 0, cause); err != nil {
		return pool.nPoison(err)
	}
	if result.Count != consumer.count || result.Tenant != consumer.tenant || uint64(len(result.KB)) != consumer.kbBytes {
		return pool.nPoison(ErrForbidden)
	}
	pool.state.mu.Lock()
	pool.provenance.n.enabled.persisted = result
	pool.state.mu.Unlock()
	return nil
}

// Fixed identity-reader construction only. It conveys neither the original
// root nor permission to execute any statement while constructing.
func CheckNativeEnabledRepositoryFactory(frame, originalRoot *gorm.DB) error {
	if frame == nil || frame.Config == nil || frame.Statement == nil || originalRoot == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	pool, ok := frame.Statement.ConnPool.(*nativeA0Pool)
	if !ok || pool == nil || pool.state == nil || pool.provenance == nil || pool.provenance.n == nil ||
		pool.provenance.n.enabled == nil || frame.Config != pool.provenance.frameConfig || frame.ConnPool != pool ||
		frame.Statement.DB != frame || frame.Statement.Context != pool.state.ctx || originalRoot.Config != pool.provenance.rootConfig {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	actual, err := nativeA0Root(originalRoot)
	if err != nil {
		return err
	}
	if actual != pool.provenance.rootPool {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err = pool.provenance.n.inventory.Check(originalRoot, true); err != nil {
		return err
	}
	if err = pool.provenance.n.inventory.Check(frame, false); err != nil {
		return err
	}
	pool.state.mu.Lock()
	valid := nativeA0IdentityValid(pool.state, pool.provenance.identity) && pool.state.phase == nativeA0Constructing &&
		pool.state.tx == nil && pool.state.conn == nil && !pool.state.pendingAcquire && !pool.state.pendingBegin &&
		pool.state.current == nil && pool.state.poison == nil && pool.state.ctx.Err() == nil
	pool.state.mu.Unlock()
	if !valid {
		return ErrNativeWikiNamespaceExpired
	}
	return nil
}

func (op *nativeEnabledDocumentOperation) checkBinding(pool *nativeA0Pool, ctx context.Context) error {
	if op == nil || pool == nil || pool.provenance == nil || pool.state == nil || op.owner == nil ||
		op.owner.state != pool.state || op.owner.provenance != pool.provenance ||
		pool.provenance.root != op.root || pool.provenance.n == nil || pool.provenance.n.enabled != op ||
		ctx == nil || ctx.Value(nativeA0FrameKey{}) != pool.state.identity || op.ledger == nil ||
		op.ledger != pool.provenance.n.d1 || op.ledger != pool.state.d1 || op.ledger.currentOwner() != op.owner || op.ledger.queryLimit != 512 {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := op.base.Err(); err != nil {
		return err
	}
	return op.composition.ValidateNativeEnabledOriginal(op.root)
}

// Called only by the types enrollment checker on the already exact N pool.
// A marker by itself cannot switch an ordinary owner into enabled mode.
func (pool *nativeA0Pool) NativeEnabledDocumentEnrollment(db *gorm.DB) error {
	// Internal context checks use a synthetic scalar view with no Statement.DB.
	// They must remain pure, including on refusal; only actual call-site views
	// capture the temporary acceptance diagnostic.
	diagnostic := func(stage, branch uint8, cause error) error {
		if db == nil || db.Statement == nil || db.Statement.DB == nil {
			return cause
		}
		return pool.provenance.n.enabled.diagnose(stage, branch, db, cause)
	}
	if pool == nil || pool.provenance == nil || pool.state == nil || pool.provenance.n == nil ||
		pool.provenance.n.enabled == nil || db == nil || db.Config == nil ||
		db.Statement == nil || db.Statement.ConnPool != pool || db.ConnPool != pool {
		if pool != nil && pool.provenance != nil && pool.provenance.n != nil && pool.provenance.n.enabled != nil {
			return diagnostic(1, 1, ErrNativeWikiNamespaceUnsupportedProfile)
		}
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if db.Config != pool.provenance.frameConfig {
		s := pool.state
		s.mu.Lock()
		c := s.current
		// Enabled-only causal-hook exception: only the exact GORM hook tx
		// carrying the live types-owned synchronous witness from the trusted
		// adapter may use a copied Config. It is bound to the exact private scan
		// Statement/query/Dest and the pending current scan slot.
		hookOK := false
		if db.Statement != nil && !db.Statement.SkipHooks && c != nil {
			hookView, hookWitness := types.NativeEnabledKnowledgeHookOf(db)
			hookOK = hookWitness && pool.enabledWitnessHookLocked(c, db, hookView) &&
				c.n.enabledD1Scan != nil && c.n.enabledD1Scan.afterQuery
			if !hookOK {
				hookOK = pool.enabledHookDerivedLocked(c, db)
			}
		}
		valid := s.phase == nativeA0Active && s.poison == nil && c != nil && c.n != nil && !c.finished && !c.finishing && c.ctx == db.Statement.Context && c.n.enabledCompletion != nil
		if valid {
			pin := c.n.enabledCompletion
			valid = pin.db == db && pin.config == db.Config && pin.ctx == c.ctx && db.Statement.DB == db && c.n.enabledIdentity != nil && (pin.stage == 1 || pin.stage == 2) && pin.headers == c.n.enabledIdentity.headerCount
		}
		if !valid && s.phase == nativeA0Active && s.poison == nil && c != nil && c.n != nil && !c.finished && !c.finishing && c.ctx == db.Statement.Context && db.Statement.DB == db {
			match := func(pin *nativeEnabledD1IssuedTerminal) bool {
				return pin != nil && pin.db == db && pin.config == db.Config && pin.ctx == c.ctx
			}
			valid = match(c.n.enabledD1Issue)
			for _, t := range c.n.d1 {
				valid = valid || match(t.enabled)
			}
		}
		valid = valid || hookOK
		valid = valid || s.phase == nativeA0Active && s.poison == nil && pool.enabledSnapshotViewLocked(c, db)
		valid = valid || s.phase == nativeA0Active && s.poison == nil && pool.enabledAccountViewLocked(c, db)
		valid = valid || s.phase == nativeA0Active && s.poison == nil && pool.enabledKeyViewLocked(c, db)
		if !valid && s.phase == nativeA0Active && s.poison == nil && c != nil && c.n != nil && c.n.enabledReleased != nil && db.Statement != nil && db.Config != nil {
			// Only an exact issued released view admitted for this live call may
			// take the released enrollment path. The synthetic no-Statement.DB
			// check view is constructed internally with the call ctx and does
			// not carry a caller-supplied DB handle; every real DB must be the
			// exact issued admitted view bound to the call context/token.
			r := c.n.enabledReleased
			if db.Statement.DB == nil && db.Statement.ConnPool == pool && db.Config.ConnPool == pool && c.ctx == db.Statement.Context {
				// Synthetic internal validation view only: requires the exact
				// live call context binding (private call key pointing to the
				// current call) plus the active sealed token for this walk
				// generation. A token-bearing caller context never carries the
				// internal call key; token presence alone is insufficient.
				call, _ := c.ctx.Value(nativeA0CallKey{}).(*NativeWikiNamespaceA0Call)
				valid = call == c && s.current == c && r.active && r.token != nil &&
					types.NativeEnabledReleasedTokenOf(c.ctx) == r.token && r.generation == types.ReleasedTokenActiveGeneration(r.token) &&
					types.ReleasedGuardRootExists(r.token)
			} else if r.active && r.token != nil && c.ctx == db.Statement.Context && db.ConnPool == pool && db.Config.ConnPool == pool &&
				db.Statement.DB == db && db.Statement.ConnPool == pool &&
				types.NativeEnabledReleasedTokenOf(db.Statement.Context) == r.token {
				// The real DB must be an exact issued guard view admitted for
				// this walk generation (nested released guards have their own
				// issued kind).
				_, _, _, admitted, generation, issued := types.ReleasedGuardViewState(r.token, db)
				valid = issued && admitted && generation == r.generation
			}
		}
		s.mu.Unlock()
		if !valid {
			return diagnostic(1, 2, ErrNativeWikiNamespaceUnsupportedProfile)
		}
	}
	if err := types.CheckNativeWikiNamespaceD1Phase(db, types.NativeWikiNamespaceD1PhaseFrame); err != nil {
		return diagnostic(2, 3, err)
	}
	return diagnostic(3, 4, pool.provenance.n.enabled.checkBinding(pool, db.Statement.Context))
}

// Construction and every repository factory run before the existing sole
// owner can touch the root. Incomplete counterparts therefore refuse without
// acquiring a connection. No collaborator is retained by the cleanup state.
func (op *nativeEnabledDocumentOperation) openFrame(ctx context.Context) (err error) {
	// The prior lease on a shared ledger may belong to another operation (a
	// bounded reauthorization/finalizer creates a fresh op with owner nil).
	// Resolve it from the synchronized owner pointer and require that exact
	// prior owner to be fully released before this lease may claim.
	priorOwner := op.owner
	if priorOwner == nil && op.ledger != nil {
		priorOwner = op.ledger.currentOwner()
	}
	if priorOwner != nil {
		prior := priorOwner.state
		if prior == nil {
			return ErrNativeWikiNamespaceReleaseUnconfirmed
		}
		select {
		case <-prior.done:
		default:
			return ErrNativeWikiNamespaceReleaseUnconfirmed
		}
		prior.mu.Lock()
		released := prior.phase == nativeA0Closed && !prior.quarantined && prior.releaseErr == nil && prior.poison == nil &&
			prior.current == nil && prior.tx == nil && prior.conn == nil && !prior.rootBusy && !prior.pendingAcquire && !prior.pendingBegin && prior.namespaceUses == 0
		prior.mu.Unlock()
		if !released {
			return ErrNativeWikiNamespaceReleaseUnconfirmed
		}
	}
	raw, err := nativeA0Root(op.root)
	if err != nil {
		return err
	}
	dialect, ok := op.root.Dialector.(*sqlite.Dialector)
	if !ok || dialect == nil || op.root.Statement.Context != context.Background() ||
		(dialect.DriverName != "" && dialect.DriverName != "sqlite3") || dialect.Conn != nil && dialect.Conn != raw {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	inventory := op.inventory
	if inventory == nil {
		inventory, err = types.CaptureNativeWikiKBGuardInventory(op.root)
		if err != nil {
			return err
		}
	} else {
		if err = inventory.Check(op.root, true); err != nil {
			return err
		}
	}
	op.inventory = inventory
	if op.ledger == nil {
		op.ledger = &nativeD1NamespaceParent{queryLimit: 512, base: op.base,
			phase: types.NativeWikiNamespaceD1PhaseFrame, affected: map[types.NativeWikiNamespaceD1Identity]struct{}{}}
	}
	// The parent operation context owns the single original 2s deadline. The
	// frame attaches only a cancel-only local child so closing the frame never
	// resets or extends the remaining original parent deadline.
	limited, cancel := context.WithCancel(ctx)
	life, endLife := context.WithCancel(context.Background())
	state := &nativeA0State{phase: nativeA0Constructing, token: &nativeA0Token{1}, cancel: cancel,
		d1:       op.ledger,
		lifetime: life, endLifetime: endLife, ready: make(chan struct{}), release: make(chan struct{}),
		changed: make(chan struct{}), done: make(chan struct{})}
	state.identity = &nativeA0Identity{state, state.token, 1}
	state.ctx = context.WithValue(limited, nativeA0FrameKey{}, state.identity)
	provenance := &nativeA0Provenance{protocol: types.NativeWikiNamespaceProtocolN,
		identity: state.identity, root: op.root, rootPool: raw, rootConfig: op.root.Config,
		dialect: dialect, driverName: dialect.DriverName, dsn: dialect.DSN, dialectConn: dialect.Conn,
		n: &nativeDefaultNamespaceProfile{inventory: inventory, original: op.base, enabled: op, d1: op.ledger}}
	owner := &nativeWikiNamespaceA0Owner{identity: state.identity, state: state, provenance: provenance, grace: nativeA0CleanupGrace}
	if claimErr := op.ledger.claimFrameOwner(priorOwner, owner); claimErr != nil {
		return claimErr
	}
	op.owner = owner
	started := false
	defer func() {
		if !started {
			cancel()
			endLife()
		}
	}()
	frame := op.root.Session(&gorm.Session{NewDB: true, Context: state.ctx, Initialized: true}).Session(&gorm.Session{})
	pool := &nativeA0Pool{state: state, provenance: provenance}
	frame.Config.ConnPool, frame.Statement.ConnPool = pool, pool
	frame.Statement.DB = frame
	owner.frame, provenance.frameConfig = frame, frame.Config
	if err = op.composition.ValidateNativeEnabledOriginal(op.root); err != nil {
		return err
	}
	if op.reads, err = op.composition.BuildNativeEnabledReads(frame); err != nil {
		return err
	}
	if op.reads.KnowledgeByID == nil || op.reads.DocumentIdentity == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	enrolled, err := types.EnrollNativeEnabledDocumentContext(state.ctx, inventory)
	if err != nil {
		return err
	}
	state.ctx, frame.Statement.Context = enrolled, enrolled
	attached, err := types.AttachNativeWikiNamespaceNFrame(frame, inventory)
	if err != nil {
		return err
	}
	frame.Config, frame.Statement = attached.Config, attached.Statement
	frame.Statement.DB = frame
	provenance.frameConfig = frame.Config
	if err = op.composition.ValidateNativeEnabledOriginal(op.root); err != nil {
		return err
	}
	state.initDenials()
	started = true
	go state.ownResources(raw)
	select {
	case <-state.ready:
		state.mu.Lock()
		cause, phase := state.initErr, state.phase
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
	if err = owner.activate(); err != nil {
		return errors.Join(err, owner.close(false, err))
	}
	return nil
}

// Fixed operation entry, called only through the exact native repository's
// root forwarding seam. No callback, query or caller-supplied factory runs.
// ReadNativeEnabledKnowledgeByID is the fixed operation entry. It returns
// only the persisted knowledge projection and error; ledger telemetry for
// tests is collected through the shared parent ledger snapshot below.
func ReadNativeEnabledKnowledgeByID(ctx context.Context, root *gorm.DB, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, error) {
	return readNativeEnabledKnowledgeByIDWithLedger(ctx, root, composition, id, nil)
}

// NativeEnabledLedgerSnapshot is a scalar-only cumulative view of the shared
// parent ledger. It contains no handles, SQL, payloads or authority and is
// used only to assert measured counters in acceptance tests.
type NativeEnabledLedgerSnapshot struct {
	Queries, DriverQueries, RegisteredRows, Rows, Raw, Encoded uint64
	Affected                                                   int
	Headers, ZeroFences, Materials, Profiles                   [25]uint64
	Lifetimes                                                  uint8
}

// snapshotLockedByState reads the ledger counters while the calling owner
// holds its state.mu, at the end of a settled lease.
func (d *nativeD1NamespaceParent) snapshotLockedByState() NativeEnabledLedgerSnapshot {
	if d == nil {
		return NativeEnabledLedgerSnapshot{}
	}
	return NativeEnabledLedgerSnapshot{Queries: d.queries, DriverQueries: d.actualDriverQueries, RegisteredRows: d.registeredRows, Rows: d.rows, Raw: d.raw, Encoded: d.encoded, Affected: len(d.affected), Headers: d.headerKinds, ZeroFences: d.zeroFenceKinds, Materials: d.materialKinds, Profiles: d.profileKinds, Lifetimes: d.lifetimes}
}

// ReadNativeEnabledKnowledgeByIDWithLedger is the same fixed entry, returning
// a scalar-only snapshot accessor of the cumulative parent ledger for test
// telemetry. It exposes no handle, SQL, payload or authority.
func ReadNativeEnabledKnowledgeByIDWithLedger(ctx context.Context, root *gorm.DB, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, func() NativeEnabledLedgerSnapshot, error) {
	var ledger *nativeD1NamespaceParent
	row, err := readNativeEnabledKnowledgeByIDWithLedger(ctx, root, composition, id, func(d *nativeD1NamespaceParent) { ledger = d })
	snapshot := func() NativeEnabledLedgerSnapshot {
		if ledger == nil {
			return NativeEnabledLedgerSnapshot{}
		}
		// Only immutable end-of-lease snapshots are published; no mutable
		// ledger fields or owner pointers are read here.
		return ledger.readSnapshot()
	}
	return row, snapshot, err
}

func readNativeEnabledKnowledgeByIDWithLedger(ctx context.Context, root *gorm.DB, composition types.NativeEnabledDocumentComposition, id string, observe func(*nativeD1NamespaceParent)) (*types.Knowledge, error) {
	if ctx == nil || id == "" || !nativeEnabledNamedPointer(composition, "github.com/Tencent/WeKnora/internal/application/service", "nativeEnabledDocumentComposition") {
		return nil, ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parentCtx, parentCancel := context.WithTimeout(ctx, 2*time.Second)
	ctx = parentCtx
	var releaseOnce sync.Once
	var committed atomic.Bool
	releaseParent := func() { releaseOnce.Do(parentCancel) }
	defer func() {
		if !committed.Load() {
			releaseParent()
		}
	}()
	if err := types.CheckNativeEnabledDocumentContext(ctx); err != nil {
		return nil, err
	}
	if err := CheckNativeEnabledOriginalRoot(root); err != nil {
		return nil, err
	}
	if err := composition.ValidateNativeEnabledOriginal(root); err != nil {
		return nil, err
	}
	count, bytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	if err != nil {
		return nil, err
	}
	ledger := &nativeD1NamespaceParent{queryLimit: 512, base: ctx, phase: types.NativeWikiNamespaceD1PhaseFrame,
		affected: map[types.NativeWikiNamespaceD1Identity]struct{}{}}
	if observe != nil {
		observe(ledger)
	}
	if err = types.CheckNativeWikiNamespaceD1Affected(ctx, ledger.affected); err != nil {
		return nil, err
	}
	if err = ledger.reserveEncoded(4*bytes + 1024*count + 4096); err != nil {
		return nil, err
	}
	if err = ledger.addAffected(2, id, 0); err != nil {
		return nil, err
	}
	if err = ledger.addAffected(3, types.CallerFromContext(ctx).UserID, 0); err != nil {
		return nil, err
	}
	if key, ok := ctx.Value(types.TenantAPIKeyScopeContextKey).(types.TenantAPIKeyScope); ok {
		copyBytes := uint64(len(key.Name))
		for _, values := range []types.StringArray{key.Capabilities, key.KnowledgeBaseIDs} {
			for _, value := range values {
				copyBytes += uint64(len(value)) + 64
			}
		}
		if err = ledger.reserveEncoded(4*copyBytes + 4096); err != nil {
			return nil, err
		}
		if err = ledger.addAffected(4, "", key.KeyID); err != nil {
			return nil, err
		}
		for _, kb := range key.KnowledgeBaseIDs {
			if err = ledger.addAffected(1, kb, 0); err != nil {
				return nil, err
			}
		}
	}
	legacy, err := types.ReserveNativeDefaultLegacyObservations(ctx)
	if err != nil {
		return nil, err
	}
	defer legacy.Abort()
	fork, err := legacy.Fork(ctx)
	if err != nil {
		return nil, err
	}
	count, bytes, err = legacy.D1CopyFootprint()
	if err != nil {
		return nil, err
	}
	if err = ledger.reserveEncoded(4*bytes + 1024*count + 4096); err != nil {
		return nil, err
	}
	op := &nativeEnabledDocumentOperation{composition: composition, root: root, base: ctx, id: id, ledger: ledger, legacy: legacy}
	if err = op.openFrame(fork); err != nil {
		return nil, op.diagnose(4, 0, nil, err)
	}
	// On any return before the confirmed release below, the sole owner is
	// fenced closed without commit; no frame-bound output closure survives.
	released := false
	defer func() {
		if !released {
			op.owner.close(false, ErrNativeEnabledDocumentIncomplete)
		}
	}()
	if _, err = op.reads.DocumentIdentity.ReadNativeEnabledDocumentIdentity(op.owner.state.ctx, id); err != nil {
		first := op.diagnose(5, 0, op.owner.frame, err)
		return nil, errors.Join(first, op.owner.close(false, err))
	}
	// Run the genuine original enabled core now that the complete fixed read
	// dependencies are installed. The frame receives an independent output
	// object whenever the incoming context already carries an output boundary;
	// no frame-bound closure is ever published to that original object.
	frameCtx, frameOut, err := forkNativeEnabledOutput(op.owner.state.ctx)
	if err != nil {
		first := op.diagnose(6, 0, op.owner.frame, err)
		return nil, errors.Join(first, op.owner.close(false, err))
	}
	op.frameOutput = frameOut
	frameCtx, op.grantSink = withNativeEnabledGrantSink(frameCtx)
	row, err := op.reads.KnowledgeByID.GetKnowledgeByIDOnly(frameCtx, id)
	if err != nil {
		first := op.diagnose(6, 0, op.owner.frame, err)
		return nil, errors.Join(first, op.owner.close(false, err))
	}
	receipt, err := op.grantSink.observation()
	if err != nil || row == nil || row.ID != id || receipt.Document != id || receipt.KB == "" || receipt.Tenant == 0 ||
		op.reads.DocumentIdentity == nil || types.NativeWikiNamespaceDocumentStamp(row) == "" {
		if err == nil {
			err = ErrForbidden
		}
		first := op.diagnose(6, 0, op.owner.frame, err)
		return nil, errors.Join(first, op.owner.close(false, err))
	}
	op.documentStamp = types.NativeWikiNamespaceDocumentStamp(row)
	if op.frameOutput != nil {
		if err = checkNativeEnabledRetainedOutput(frameCtx, op.frameOutput); err != nil {
			first := op.diagnose(6, 0, op.owner.frame, err)
			return nil, errors.Join(first, op.owner.close(false, err))
		}
	}
	op.grantSink.retireKey()
	// Release the sole owner with commit BEFORE any fresh original-root read.
	if err = op.owner.close(true, nil); err != nil {
		op.legacy.Quarantine()
		return nil, err
	}
	released = true
	if err = op.confirmReleased(); err != nil {
		op.legacy.Quarantine()
		return nil, err
	}
	// Fresh original-root reads belong to the same cumulative parent budget.
	// The conservative reservation covers CheckReleased plus the fresh
	// original Authorize and the original RetainForOutput revalidation.
	// Every fresh original-root phase is charged to the same cumulative
	// parent ledger before it runs. The full contract bounds are reserved up
	// front: CheckReleased plus one fresh original Authorize (110) and the
	// original RetainForOutput immediate revalidation (110).
	if err = op.base.Err(); err != nil {
		return nil, err
	}
	if err = CheckNativeEnabledOriginalRoot(root); err != nil {
		return nil, err
	}
	if err = composition.ValidateNativeEnabledOriginal(root); err != nil {
		return nil, err
	}
	// Fresh original-root reauthorization runs on a new fixed bounded native
	// lease (same remaining parent deadline, cumulative ledger): the enabled
	// released observation walk on that lease's own Tx, then identity read,
	// original-policy Authorize, and the immediate retained-output
	// revalidation, each compared with the active frame receipt.
	if err = op.boundedFreshReceipt(receipt); err != nil {
		return nil, err
	}
	freshCtx := restoreNativeEnabledOutput(op.base, originalEnabledOutput(op.base))
	// The retained output closure revalidates through the same fixed bounded
	// reauthorization on its own fresh lease; it never reuses an original
	// unbounded grant past its closed frame. The fresh original-policy
	// authorization above is the one immediate revalidation; the registered
	// closure supplies the final retained revalidation at output time.
	retained := &nativeEnabledBoundedRetained{op: op, receipt: receipt}
	preparedOutput, err := newPreparedRetainedOutput(freshCtx, retained, releaseParent)
	if err != nil {
		return nil, err
	}
	prepared, err := types.PrepareNativeNamespaceLegacyUnion(op.legacy)
	if err != nil {
		return nil, err
	}
	if err = types.PrepareNativeNamespaceLegacyMerge(prepared); err != nil {
		return nil, err
	}
	// The prepared merge holds the legacy reservation lock from here on:
	// every failure or panic path before FinishPrepared releases it.
	mergeCommitted := false
	defer func() {
		if !mergeCommitted {
			prepared.AbortPrepared()
		}
	}()
	// Cancellation is checked after all blocking locks and before either
	// observation assignment; no DB or callback runs while locks are held.
	if err = op.base.Err(); err != nil {
		return nil, err
	}
	// One commit section under the output boundary mutex: publish the retained
	// check and apply the prepared legacy observations together, so a
	// concurrent finalizer can never observe the check before both are fixed.
	if err = commitNativeEnabledRetainedOutput(freshCtx, preparedOutput, prepared); err != nil {
		return nil, err
	}
	mergeCommitted = true
	committed.Store(true)
	return row, nil
}

// boundedReauthorize opens one fresh fixed native lease on the same remaining
// parent deadline and cumulative ledger, runs the identity read, and invokes
// fn with a bounded original-policy Authorize bound to that lease. Every
// returned grant/observation is compared by the caller to the active receipt.
// The lease is always closed before returning; no grant or handle outlives
// it.
func (op *nativeEnabledDocumentOperation) boundedReauthorize(withReleasedWalk bool, fn func(authorize func() (types.NativeEnabledDocumentObservation, error)) error) (err error) {
	if op == nil || op.composition == nil || op.root == nil || op.ledger == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	// The fresh lease shares the cumulative parent ledger: its own pool
	// admission charges each query attempt once into that ledger. The filter
	// marker is deny-only telemetry for the fresh phase, never a second charge.
	scratch := types.WithNativeEnabledFreshCharge(types.WithLegacyReadScope(op.base), op)
	fresh := &nativeEnabledDocumentOperation{composition: op.composition, root: op.root, base: scratch, origCtx: op.base, legacy: op.legacy, id: op.id, ledger: op.ledger, walkTenant: op.persisted.Tenant}
	if err = fresh.openFrame(scratch); err != nil {
		return err
	}
	finished := false
	defer func() {
		if finished {
			return
		}
		value := recover()
		cause := err
		if value != nil {
			cause = ErrNativeWikiNamespacePanic
		}
		_ = fresh.owner.close(false, cause)
		if value != nil {
			panic(value)
		}
	}()
	if withReleasedWalk {
		// A2: run the released observation walk (original union/scratch
		// guard walk) in the enabled released sub-mode on this same lease/Tx
		// before its identity/Authorize work. No root handle is used.
		if err = fresh.runEnabledReleasedWalk(op.legacy); err != nil {
			return err
		}
	}
	if _, err = fresh.reads.DocumentIdentity.ReadNativeEnabledDocumentIdentity(fresh.owner.state.ctx, op.id); err != nil {
		return err
	}
	reader, ok := fresh.reads.OriginalReader.(*DocumentReader)
	if !ok || reader == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	persisted := fresh.persisted
	if persisted.Count != 1 || persisted.KB == "" || persisted.Tenant == 0 {
		return ErrForbidden
	}
	authorize := func() (types.NativeEnabledDocumentObservation, error) {
		grant, aerr := reader.Authorize(fresh.owner.state.ctx, persisted.KB, op.id, types.DocumentRead)
		if aerr != nil {
			return types.NativeEnabledDocumentObservation{}, aerr
		}
		return grant.PlainObservation(), nil
	}
	if err = fn(authorize); err != nil {
		return err
	}
	finished = true
	if err = fresh.owner.close(true, nil); err != nil {
		op.legacy.Quarantine()
		return err
	}
	if err = fresh.confirmReleased(); err != nil {
		op.legacy.Quarantine()
		return err
	}
	return nil
}

// boundedFreshReceipt runs the fresh bounded original-root reauthorization
// after confirmed release: one identity read and one original-policy
// Authorize compared with the active frame receipt. It runs on a new fixed
// lease under the remaining parent deadline.
func (op *nativeEnabledDocumentOperation) boundedFreshReceipt(receipt types.NativeEnabledDocumentObservation) error {
	return op.boundedReauthorize(true, func(authorize func() (types.NativeEnabledDocumentObservation, error)) error {
		obs, err := authorize()
		if err != nil {
			return err
		}
		if !NativeEnabledObservationMatches(receipt, obs) {
			return ErrForbidden
		}
		return nil
	})
}

// nativeEnabledBoundedRetained is the retained output check for the enabled
// terminal: its Revalidate runs the fixed bounded reauthorization on a fresh
// lease under the same remaining parent deadline, never the original
// unbounded grant.
type nativeEnabledBoundedRetained struct {
	op      *nativeEnabledDocumentOperation
	receipt types.NativeEnabledDocumentObservation
}

func (g *nativeEnabledBoundedRetained) Revalidate(ctx context.Context) error {
	if g == nil || g.op == nil {
		return ErrForbidden
	}
	return g.op.boundedReauthorize(false, func(authorize func() (types.NativeEnabledDocumentObservation, error)) error {
		obs, err := authorize()
		if err != nil {
			return err
		}
		if !NativeEnabledObservationMatches(g.receipt, obs) {
			return ErrForbidden
		}
		return nil
	})
}

// NativeEnabledFreshAttempt is the trusted-filter runtime charge for each
// actual fresh original-root Query/Row attempt. Each attempt is charged
// against the same cumulative parent ledger before its driver call; when the
// frozen 512-query parent cap would be exceeded the attempt is refused. This
// charges attempts, not scan/hydration allocations, which remain bounded by the
// original query caps and the parent raw/encoded/affected limits.
func (op *nativeEnabledDocumentOperation) NativeEnabledFreshAttempt(ctx context.Context) error {
	if op == nil || op.ledger == nil {
		return ErrNativeWikiNamespaceUnsupportedProfile
	}
	if ctx == nil || ctx.Err() != nil {
		return context.Canceled
	}
	// Query attempts are charged by the pool's own D1 admission into the same
	// cumulative parent ledger; this observer only refuses once the frozen
	// parent query ceiling is already exhausted. It performs no second charge.
	if op.ledger.queries >= op.ledger.queryCeiling() {
		return &types.WikiMetadataReadBudgetError{}
	}
	op.freshAttempts++
	return nil
}

// confirmReleased proves the frame's sole owner finished a non-quarantined
// release with no retained connection, transaction, call or use.
func (op *nativeEnabledDocumentOperation) confirmReleased() error {
	if op == nil || op.owner == nil || op.owner.state == nil {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	s := op.owner.state
	select {
	case <-s.done:
	default:
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.phase != nativeA0Closed || s.quarantined || s.releaseErr != nil || s.current != nil || s.tx != nil ||
		s.conn != nil || s.rootBusy || s.pendingBegin || s.driverInFlight != 0 || s.namespaceUses != 0 {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	return nil
}
