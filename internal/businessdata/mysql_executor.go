package businessdata

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// IsQueryTimeoutError reports whether an error is MySQL's own statement
// timeout/interruption (ER_QUERY_TIMEOUT 3024, lock wait timeout 1205 or
// query interrupted 1317). It never exposes driver text.
func IsQueryTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 3024, 1205, 1317:
			return true
		}
	}
	return false
}

// MySQLSessionProvider is the controlled MySQL adapter for the P0-B2
// executor slice. It enforces read-only sessions and transactions, positive
// server statement timeouts, socket deadlines, physical pool limits (open<=5,
// idle<=2) and a shared local execution permit (cap 3) across sources and
// generations. Global quota/audit remains the trusted AdmissionGate's job.
type MySQLSessionProvider struct {
	now            NowFunc
	permits        chan struct{}
	mu             sync.Mutex
	closed         bool
	sources        map[string]*mysqlSourceState
	openLimit      int
	idleLimit      int
	controlReserve int
	probeLimit     int
	peakPermits    int
	dialTimout     time.Duration
	// probePrePublish is a test-only hook invoked after a successful probe and
	// before the generation CAS publish. Production leaves it nil.
	probePrePublish func(endpoint SourceEndpoint)
}

type mysqlSourceState struct {
	endpoint      SourceEndpoint
	activeGen     int64
	idle          []*mysqlPooledConn
	open          int
	probes        int
	controlActive bool
	maxOpen       int
}

type mysqlPooledConn struct {
	conn       driver.Conn
	raw        net.Conn
	sourceID   string
	generation int64
	broken     bool
}

// NewMySQLSessionProvider constructs a controlled provider with the D0
// physical pool limits (open 5, idle 2) and shared execution permit cap 3.
func NewMySQLSessionProvider(now NowFunc) *MySQLSessionProvider {
	if now == nil {
		now = time.Now
	}
	return &MySQLSessionProvider{
		now:            now,
		permits:        make(chan struct{}, DefaultMaxConcurrentQueries),
		sources:        make(map[string]*mysqlSourceState),
		openLimit:      DefaultMaxOpenConnections,
		idleLimit:      DefaultMaxIdleConnections,
		controlReserve: 1,
		probeLimit:     2,
		dialTimout:     2 * time.Second,
	}
}

func (p *MySQLSessionProvider) recordOpenLocked(st *mysqlSourceState) {
	if st.open > st.maxOpen {
		st.maxOpen = st.open
	}
}

func (p *MySQLSessionProvider) execOpenCap() int {
	limit := p.openLimit - p.controlReserve
	if limit < 1 {
		limit = 1
	}
	return limit
}

// Open acquires one shared local execution permit, reuses an idle
// generation-matching connection or reserves a physical slot inside the
// source-wide open budget (execution+probes may use openLimit-controlReserve;
// one slot is reserved for the termination observer), configures the read-only
// session and positive server timeout, verifies the readback and starts a
// read-only transaction. Failures before any SQL (validation, permit/slot
// refusal, dial) return a structured SessionOpenError with Dispatched=false and
// release both permit and slot. Failures after setup SQL may have been sent
// keep the permit/slot and return Dispatched=true with the holder session so
// the caller must fence and run the termination state machine.
func (p *MySQLSessionProvider) Open(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
	serverTimeoutMS int,
) (ExecSession, error) {
	if p == nil {
		return nil, &SessionOpenError{Phase: "provider", Dispatched: false, Code: CodeSourceUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := endpoint.Validate(); err != nil {
		return nil, &SessionOpenError{Phase: "validate", Dispatched: false, Code: CodeSourceUnavailable}
	}
	if !validateTLSModeForLoopback(endpoint) {
		return nil, &SessionOpenError{Phase: "validate", Dispatched: false, Code: CodeSourceUnavailable}
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return nil, &SessionOpenError{Phase: "validate", Dispatched: false, Code: CodeSourceUnavailable}
	}
	if serverTimeoutMS < 1 || serverTimeoutMS > MaxServerTimeoutMS {
		return nil, &SessionOpenError{Phase: "validate", Dispatched: false, Code: CodeTimedOut}
	}
	if err := ctx.Err(); err != nil {
		code := CodeCanceled
		if errors.Is(err, context.DeadlineExceeded) {
			code = CodeTimedOut
		}
		return nil, &SessionOpenError{Phase: "validate", Dispatched: false, Code: code}
	}

	// Shared execution permit across all sources and generations. No local
	// waiting queue: saturated permits fail immediately.
	select {
	case p.permits <- struct{}{}:
	default:
		return nil, &SessionOpenError{Phase: "permit", Dispatched: false, Code: CodeConcurrencyLimited}
	}
	p.mu.Lock()
	if len(p.permits) > p.peakPermits {
		p.peakPermits = len(p.permits)
	}
	releasePermit := func() {
		select {
		case <-p.permits:
		default:
		}
	}

	if p.closed {
		p.mu.Unlock()
		releasePermit()
		return nil, &SessionOpenError{Phase: "provider", Dispatched: false, Code: CodeSourceUnavailable}
	}
	st, ok := p.sources[endpoint.SourceID]
	if !ok {
		st = &mysqlSourceState{activeGen: endpoint.Generation, endpoint: endpoint}
		p.sources[endpoint.SourceID] = st
	}
	// The endpoint generation must equal the provider's current active
	// generation for this source; an unrotated generation is never opened.
	if endpoint.Generation != st.activeGen {
		p.mu.Unlock()
		releasePermit()
		return nil, &SessionOpenError{Phase: "generation", Dispatched: false, Code: CodeSourceUnavailable}
	}
	pooled := p.takeIdleLocked(st, endpoint.Generation)
	if pooled == nil {
		if !p.reserveExecSlotLocked(st) {
			p.mu.Unlock()
			releasePermit()
			return nil, &SessionOpenError{Phase: "pool", Dispatched: false, Code: CodeConcurrencyLimited}
		}
	}
	p.mu.Unlock()

	if pooled == nil {
		newPooled, err := p.dial(ctx, endpoint, secret)
		if err != nil {
			p.releaseOpenSlot(endpoint.SourceID)
			releasePermit()
			return nil, &SessionOpenError{Phase: "dial", Dispatched: false, Code: CodeSourceUnavailable}
		}
		pooled = newPooled
	}

	sess := &mysqlExecSession{
		provider:        p,
		pooled:          pooled,
		endpoint:        endpoint,
		serverTimeoutMS: serverTimeoutMS,
		lastCtx:         ctx,
		permitHeld:      true,
	}
	if err := sess.setup(ctx); err != nil {
		// Setup SQL (SET / readback / BEGIN) may already have reached the
		// server. Fence the transport but keep the permit and physical slot
		// reserved; the caller must run the termination state machine and
		// release only on durably confirmed termination.
		code := CodeSourceUnavailable
		if ce := CodeOf(err); ce.Valid() {
			code = ce
		}
		_ = sess.Close()
		return nil, &SessionOpenError{
			Phase: "setup",
			Thread: ThreadIdentity{
				ConnectionID: sess.connID, SourceGeneration: endpoint.Generation,
				ServerUUID: sess.serverUUID,
			},
			Dispatched: true,
			Holder:     sess,
			Code:       code,
		}
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = sess.Close()
		return nil, &SessionOpenError{
			Phase: "provider",
			Thread: ThreadIdentity{
				ConnectionID: sess.connID, SourceGeneration: endpoint.Generation,
				ServerUUID: sess.serverUUID,
			},
			Dispatched: true,
			Holder:     sess,
			Code:       CodeSourceUnavailable,
		}
	}
	p.mu.Unlock()
	return sess, nil
}

// reserveExecSlotLocked reserves one physical connection slot for execution
// or probe within the exec/probe budget (openLimit minus the controlled
// observer reservation). Caller holds p.mu.
func (p *MySQLSessionProvider) reserveExecSlotLocked(st *mysqlSourceState) bool {
	if st.open >= p.execOpenCap() {
		return false
	}
	st.open++
	p.recordOpenLocked(st)
	return true
}

// reserveControlLocked reserves the single controlled observer slot inside
// the same physical source budget. Caller holds p.mu.
func (p *MySQLSessionProvider) reserveControlLocked(st *mysqlSourceState) bool {
	if st.controlActive || st.open >= p.openLimit {
		return false
	}
	st.controlActive = true
	st.open++
	p.recordOpenLocked(st)
	return true
}

func (p *MySQLSessionProvider) releaseControlSlot(sourceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok {
		if st.controlActive {
			st.controlActive = false
			if st.open > 0 {
				st.open--
			}
		}
	}
}

func (p *MySQLSessionProvider) releaseOpenSlot(sourceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok && st.open > 0 {
		st.open--
	}
}

// takeIdleLocked pops one idle connection matching the generation and closes
// all other idle connections (stale generations or broken ones), keeping
// physical open accounting accurate. It requires p.mu held.
func (p *MySQLSessionProvider) takeIdleLocked(st *mysqlSourceState, generation int64) *mysqlPooledConn {
	var match *mysqlPooledConn
	var stale []*mysqlPooledConn
	kept := st.idle[:0]
	for _, c := range st.idle {
		switch {
		case match == nil && c.generation == generation && !c.broken:
			match = c
		case c.generation == generation && !c.broken:
			kept = append(kept, c)
		default:
			stale = append(stale, c)
		}
	}
	st.idle = kept
	for _, c := range stale {
		if st.open > 0 {
			st.open--
		}
		closePooledConn(c)
	}
	return match
}

func (p *MySQLSessionProvider) dial(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
) (*mysqlPooledConn, error) {
	cfg := mysql.NewConfig()
	cfg.User = secret.Username
	cfg.Passwd = secret.Password
	cfg.Net = endpoint.Network
	cfg.Addr = endpoint.Address
	cfg.DBName = endpoint.Database
	cfg.TLSConfig = endpoint.TLSMode
	cfg.Timeout = p.dialTimout
	cfg.ParseTime = false
	cfg.MultiStatements = false
	// Values are always supplied as ? parameters from the compact typed
	// compiler. The vetted driver interpolates them with its own escaping
	// (handling current sql_mode/NO_BACKSLASH_ESCAPES); business SQL text is
	// never assembled from client input by this package. Multi-statements
	// remain disabled.
	cfg.InterpolateParams = true
	cfg.AllowNativePasswords = true
	cfg.Logger = &mysql.NopLogger{}

	var raw net.Conn
	dialer := &net.Dialer{Timeout: p.dialTimout}
	cfg.DialFunc = func(dctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(dctx, network, addr)
		if err != nil {
			return nil, err
		}
		raw = c
		if deadline, ok := ctx.Deadline(); ok {
			_ = c.SetDeadline(deadline)
		}
		return c, nil
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	conn, err := connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		_ = conn.Close()
		return nil, errors.New("no net conn")
	}
	return &mysqlPooledConn{conn: conn, raw: raw, sourceID: endpoint.SourceID, generation: endpoint.Generation}, nil
}

func deadlineFromContext(ctx context.Context, fallback time.Duration) time.Time {
	if ctx != nil {
		if d, ok := ctx.Deadline(); ok {
			return d
		}
	}
	return time.Now().Add(fallback)
}

func execNamed(args []any) []driver.NamedValue {
	if len(args) == 0 {
		return nil
	}
	named := make([]driver.NamedValue, len(args))
	for i, a := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: normalizeDriverArg(a)}
	}
	return named
}

// normalizeDriverArg converts our compiled bind values (int, int64, float64,
// string, bool) into driver.Value types accepted by go-sql-driver, without
// any float conversion for integers.
func normalizeDriverArg(v any) driver.Value {
	switch x := v.(type) {
	case nil, int64, float64, bool, []byte, string, time.Time:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case uint:
		return uint64(x)
	case uint32:
		return uint64(x)
	case uint16:
		return uint64(x)
	case uint8:
		return int64(x)
	case float32:
		return float64(x)
	default:
		return x
	}
}

type mysqlExecSession struct {
	provider        *MySQLSessionProvider
	pooled          *mysqlPooledConn
	endpoint        SourceEndpoint
	serverTimeoutMS int
	connID          int64
	serverUUID      string
	tx              driver.Tx
	currentRows     *driverRowsSource
	lastCtx         context.Context
	broken          bool
	closed          bool
	permitHeld      bool
	mu              sync.Mutex
	// Business SELECT sent-point binding supplied by the executor via
	// ArmBusinessSQLDispatch. It is invoked exactly once from Query only after
	// the driver returned a row stream (the statement was handed to the
	// driver/server). Setup and EXPLAIN never use or clear it.
	dispatchBinding *SQLLaunchBinding
	dispatchHook    func(SQLDispatchReceipt)
	lastReceipt     SQLDispatchReceipt
}

// ArmBusinessSQLDispatch binds the per-dispatch receipt callback. The
// adapter records a receipt only at the actual business SELECT send point
// (Query after the driver returns a row stream). ArmTimeout/Explain/setup do
// not emit receipts.
func (s *mysqlExecSession) ArmBusinessSQLDispatch(binding SQLLaunchBinding, onSent func(SQLDispatchReceipt)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || onSent == nil || binding.queryID == "" || binding.token == "" || binding.nonce == "" {
		s.dispatchBinding = nil
		s.dispatchHook = nil
		return
	}
	cp := binding
	s.dispatchBinding = &cp
	s.dispatchHook = onSent
}

// BusinessSQLSentReceipt returns the adapter-issued receipt for the most
// recent business SELECT send point, if any. The executor uses this to prove
// sql_started_at; adapter/setup/EXPLAIN never set it.
func (s *mysqlExecSession) BusinessSQLSentReceipt() (SQLDispatchReceipt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastReceipt.issued {
		return s.lastReceipt, true
	}
	return SQLDispatchReceipt{}, false
}

func (s *mysqlExecSession) setSocketDeadline(ctx context.Context) {
	if s.pooled == nil || s.pooled.raw == nil {
		return
	}
	_ = s.pooled.raw.SetDeadline(deadlineFromContext(ctx, MaxAttemptTotal))
}

func (s *mysqlExecSession) setup(ctx context.Context) error {
	s.setSocketDeadline(ctx)
	execer, ok := s.pooled.conn.(driver.ExecerContext)
	if !ok {
		return codeError(CodeSourceUnavailable)
	}
	queryer, ok := s.pooled.conn.(driver.QueryerContext)
	if !ok {
		return codeError(CodeSourceUnavailable)
	}
	for _, stmt := range []string{
		"SET SESSION TRANSACTION READ ONLY",
		"SET SESSION max_execution_time = " + strconv.Itoa(s.serverTimeoutMS),
		"SET SESSION innodb_lock_wait_timeout = 1",
		"SET SESSION lock_wait_timeout = 1",
	} {
		if _, err := execer.ExecContext(ctx, stmt, nil); err != nil {
			return classifySetupError(ctx, err)
		}
	}
	rows, err := queryer.QueryContext(ctx,
		"SELECT @@session.transaction_read_only, @@session.max_execution_time, CONNECTION_ID(), @@server_uuid", nil)
	if err != nil {
		return classifySetupError(ctx, err)
	}
	dest := make([]driver.Value, 4)
	nextErr := rows.Next(dest)
	_ = rows.Close()
	if nextErr != nil {
		return codeError(CodeSourceUnavailable)
	}
	readOnly, ok1 := driverInt64(dest[0])
	maxExec, ok2 := driverInt64(dest[1])
	connID, ok3 := driverInt64(dest[2])
	uuid, ok4 := driverStringValue(dest[3])
	if !ok1 || !ok2 || !ok3 || !ok4 || readOnly != 1 ||
		maxExec != int64(s.serverTimeoutMS) || connID <= 0 || uuid == "" || len(uuid) > 128 {
		return codeError(CodeSourceUnavailable)
	}
	s.connID = connID
	s.serverUUID = uuid
	beginner, ok := s.pooled.conn.(driver.ConnBeginTx)
	if !ok {
		return codeError(CodeSourceUnavailable)
	}
	tx, err := beginner.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
	if err != nil {
		return classifySetupError(ctx, err)
	}
	s.tx = tx
	return nil
}

func classifySetupError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return codeError(CodeTimedOut)
		}
		return codeError(CodeCanceled)
	}
	if IsQueryTimeoutError(err) {
		return codeError(CodeTimedOut)
	}
	return codeError(CodeSourceUnavailable)
}

func driverInt64(v driver.Value) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case uint64:
		return int64(x), true
	case []byte:
		n, err := strconv.ParseInt(string(x), 10, 64)
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func driverStringValue(v driver.Value) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, x != ""
	case []byte:
		s := string(x)
		return s, s != ""
	default:
		return "", false
	}
}

// Arming the server timeout reads back the positive value before the
// business SELECT is allowed.
func (s *mysqlExecSession) ArmTimeout(ctx context.Context, milliseconds int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return codeError(CodeSourceUnavailable)
	}
	if milliseconds < 1 || milliseconds > MaxServerTimeoutMS {
		return codeError(CodeTimedOut)
	}
	s.lastCtx = ctx
	s.setSocketDeadline(ctx)
	execer, ok := s.pooled.conn.(driver.ExecerContext)
	if !ok {
		s.broken = true
		return codeError(CodeSourceUnavailable)
	}
	queryer, ok := s.pooled.conn.(driver.QueryerContext)
	if !ok {
		s.broken = true
		return codeError(CodeSourceUnavailable)
	}
	setSQL := "SET SESSION max_execution_time = " + strconv.Itoa(milliseconds)
	if _, err := execer.ExecContext(ctx, setSQL, nil); err != nil {
		s.broken = true
		return classifySetupError(ctx, err)
	}
	rows, err := queryer.QueryContext(ctx, "SELECT @@session.max_execution_time", nil)
	if err != nil {
		s.broken = true
		return classifySetupError(ctx, err)
	}
	dest := make([]driver.Value, 1)
	nextErr := rows.Next(dest)
	_ = rows.Close()
	got, ok := driverInt64(dest[0])
	if nextErr != nil || !ok || got != int64(milliseconds) {
		s.broken = true
		return codeError(CodeSourceUnavailable)
	}
	s.serverTimeoutMS = milliseconds
	return nil
}

// Explain runs the compiled fixed EXPLAIN FORMAT=JSON template with bound
// arguments inside the read-only transaction and returns the plan JSON.
func (s *mysqlExecSession) Explain(ctx context.Context, explainSQL string, args []any) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, codeError(CodeSourceUnavailable)
	}
	s.lastCtx = ctx
	if err := verifyReadOnlyExplainSQL(explainSQL); err != nil {
		return nil, err
	}
	s.setSocketDeadline(ctx)
	rows, err := s.queryDriverInterpolated(ctx, explainSQL, args)
	if err != nil {
		s.broken = true
		return nil, err
	}
	defer func() {
		if rows != nil {
			_ = rows.Close()
		}
	}()
	cols := rows.Columns()
	if len(cols) < 1 {
		s.broken = true
		return nil, codeError(CodeOutputEncodingError)
	}
	dest := make([]driver.Value, len(cols))
	nextErr := rows.Next(dest)
	if nextErr != nil {
		s.broken = true
		return nil, nextErr
	}
	plan, ok := dest[0].([]byte)
	if !ok {
		if str, ok2 := dest[0].(string); ok2 {
			plan = []byte(str)
		} else {
			s.broken = true
			return nil, codeError(CodeOutputEncodingError)
		}
	}
	if len(plan) > MaxRPCBytes {
		s.broken = true
		return nil, codeError(CodeOutputEncodingError)
	}
	out := make([]byte, len(plan))
	copy(out, plan)
	// Drain any remaining (should be none for EXPLAIN FORMAT=JSON).
	for {
		extra := make([]driver.Value, len(cols))
		err := rows.Next(extra)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.broken = true
			return nil, err
		}
	}
	return out, nil
}

// queryDriver executes a parameterized SELECT via server-side prepared
// statements (binary protocol), keeping every argument as ?. MySQL 8.0 does
// not permit PREPARE for EXPLAIN, so the EXPLAIN preflight uses the vetted
// driver interpolation path below; business SELECT always uses PREPARE.
func (s *mysqlExecSession) queryDriver(ctx context.Context, sqlText string, args []any) (driver.Rows, error) {
	preparer, ok := s.pooled.conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, codeError(CodeSourceUnavailable)
	}
	stmt, err := preparer.PrepareContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	queryStmt, ok := stmt.(driver.StmtQueryContext)
	if !ok {
		_ = stmt.Close()
		return nil, codeError(CodeSourceUnavailable)
	}
	rows, err := queryStmt.QueryContext(ctx, execNamed(args))
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	return &stmtRows{Rows: rows, stmt: stmt}, nil
}

// queryDriverInterpolated runs the fixed EXPLAIN template. go-sql-driver
// with InterpolateParams=true substitutes the typed ? arguments using its
// own escaping (respecting NO_BACKSLASH_ESCAPES) because MySQL does not
// allow server-side PREPARE of EXPLAIN statements. The SQL text comes only
// from the compiled template, never from client SQL.
func (s *mysqlExecSession) queryDriverInterpolated(
	ctx context.Context,
	sqlText string,
	args []any,
) (driver.Rows, error) {
	queryer, ok := s.pooled.conn.(driver.QueryerContext)
	if !ok {
		return nil, codeError(CodeSourceUnavailable)
	}
	return queryer.QueryContext(ctx, sqlText, execNamed(args))
}

// stmtRows closes both the row stream and the server-side prepared statement.
type stmtRows struct {
	driver.Rows
	stmt driver.Stmt
}

func (r *stmtRows) Close() error {
	err := r.Rows.Close()
	if serr := r.stmt.Close(); err == nil {
		err = serr
	}
	return err
}

// Query runs one compiled read-only SELECT with bound parameters and returns
// a pull-based RowSource. The row buffer is owned by the driver and copied
// before the next pull by ScanRows.
func (s *mysqlExecSession) Query(ctx context.Context, sqlText string, args []any) (RowSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, codeError(CodeSourceUnavailable)
	}
	s.lastCtx = ctx
	if err := verifyReadOnlySelectSQL(sqlText); err != nil {
		return nil, err
	}
	s.setSocketDeadline(ctx)
	rows, err := s.queryDriver(ctx, sqlText, args)
	if err != nil {
		s.broken = true
		return nil, err
	}
	// Business SELECT was handed to the driver and the server returned a row
	// stream: issue the adapter-bound receipt exactly once at this point.
	if s.dispatchBinding != nil && s.dispatchHook != nil {
		b := *s.dispatchBinding
		receipt := SQLDispatchReceipt{
			issued: true, queryID: b.queryID, token: b.token, nonce: b.nonce,
		}
		s.lastReceipt = receipt
		hook := s.dispatchHook
		s.dispatchBinding = nil
		s.dispatchHook = nil
		hook(receipt)
	}
	src := &driverRowsSource{rows: rows}
	s.currentRows = src
	return src, nil
}

func (s *mysqlExecSession) ConnectionID() int64 { return s.connID }

// ExecutionServerUUID returns the server UUID read on this execution
// connection during setup. It is the actual server that ran the connection's
// statements, not a catalog guess.
func (s *mysqlExecSession) ExecutionServerUUID() string { return s.serverUUID }

// Close fences the transport: it closes the current row stream, marks the
// session broken and closes the underlying network connection immediately so
// an in-flight statement can be interrupted. It never releases the local
// execution permit or the physical source slot; only Release (after clean
// completion or durably confirmed termination) may do that.
func (s *mysqlExecSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.broken = true
	if s.currentRows != nil {
		_ = s.currentRows.Close()
		s.currentRows = nil
	}
	if s.tx != nil {
		_ = s.tx.Rollback()
		s.tx = nil
	}
	if s.pooled != nil {
		closePooledConn(s.pooled)
	}
	return nil
}

// Release performs a clean finish: it closes the current row stream, rolls
// back the read-only transaction and returns the connection to the bounded
// idle pool only when every cleanup step succeeds. If rows close, rollback,
// cancellation state or any cleanup step is uncertain, the transport is
// fenced and the execution permit and physical source slot stay held: Release
// returns a fixed error and does NOT clear permitHeld. The caller must run
// the observer/durable-confirm/quarantine path and call ReleaseConfirmed only
// after durable confirmation.
func (s *mysqlExecSession) Release() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if !s.permitHeld {
		s.mu.Unlock()
		return nil
	}
	if s.closed {
		s.mu.Unlock()
		return codeError(CodeSourceUnavailable)
	}
	s.closed = true
	var cleanupErr error
	if s.currentRows != nil {
		if err := s.currentRows.Close(); err != nil {
			cleanupErr = err
		}
		s.currentRows = nil
	}
	if cleanupErr == nil && s.lastCtx != nil && s.lastCtx.Err() != nil {
		cleanupErr = s.lastCtx.Err()
	}
	if cleanupErr == nil && s.tx != nil {
		if err := s.tx.Rollback(); err != nil {
			cleanupErr = err
		}
		s.tx = nil
	}
	s.tx = nil
	if cleanupErr != nil {
		s.broken = true
		if s.pooled != nil {
			closePooledConn(s.pooled)
		}
		s.mu.Unlock()
		return codeError(CodeSourceUnavailable)
	}
	pooled := s.pooled
	s.pooled = nil
	broken := s.broken
	s.permitHeld = false
	p := s.provider
	s.mu.Unlock()
	p.releaseCapacity(s.endpoint.SourceID, pooled, broken)
	return nil
}

// ReleaseConfirmed releases the execution permit and physical source slot
// only after a durably confirmed termination (or a clean release). It fences
// the transport and is idempotent.
func (s *mysqlExecSession) ReleaseConfirmed() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if !s.permitHeld {
		s.mu.Unlock()
		return nil
	}
	s.permitHeld = false
	s.broken = true
	s.closed = true
	if s.tx != nil {
		_ = s.tx.Rollback()
		s.tx = nil
	}
	if s.currentRows != nil {
		_ = s.currentRows.Close()
		s.currentRows = nil
	}
	pooled := s.pooled
	s.pooled = nil
	p := s.provider
	s.mu.Unlock()
	if p == nil {
		closePooledConn(pooled)
		return nil
	}
	p.releaseCapacity(s.endpoint.SourceID, pooled, true)
	return nil
}

// releaseCapacity returns the permit and source slot after a clean release or
// a durably confirmed termination. A broken/closed/foreign-generation
// connection is physically closed; a clean in-generation one may be parked in
// the bounded idle pool.
func (p *MySQLSessionProvider) releaseCapacity(sourceID string, pooled *mysqlPooledConn, broken bool) {
	if p == nil {
		closePooledConn(pooled)
		return
	}
	if pooled == nil {
		releasePermit(p)
		return
	}
	p.mu.Lock()
	if p.closed {
		pooled.broken = true
	}
	st := p.sources[sourceID]
	if st == nil || broken || pooled.broken || pooled.generation != st.activeGen {
		if st != nil && st.open > 0 {
			st.open--
		}
		p.mu.Unlock()
		closePooledConn(pooled)
		releasePermit(p)
		return
	}
	if len(st.idle) < p.idleLimit {
		st.idle = append(st.idle, pooled)
		p.mu.Unlock()
		releasePermit(p)
		return
	}
	if st.open > 0 {
		st.open--
	}
	p.mu.Unlock()
	closePooledConn(pooled)
	releasePermit(p)
}

func closePooledConn(c *mysqlPooledConn) {
	if c == nil {
		return
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	if c.raw != nil {
		_ = c.raw.Close()
	}
}

func releasePermit(p *MySQLSessionProvider) {
	select {
	case <-p.permits:
	default:
	}
}

// errStaleGeneration is returned when a probe finished after a newer active
// generation was already published; the stale probe must not overwrite it.
var errStaleGeneration = &Error{Code: CodeSourceUnavailable}

// RotateGeneration probes a new credential/generation on one bounded probe
// connection reserved inside the shared source physical budget (concurrent
// probes are capped and counted against openLimit). The active generation is
// published only by a successful probe whose expected generation still
// matches the current active generation (CAS); a failed probe, a stale probe
// finishing after a newer publish, or a probe racing concurrently never
// overwrites newer configuration or closes old-generation in-flight sessions.
// Old idle connections are closed on success; in-flight old-generation
// sessions drain and still count toward openLimit until they release.
func (p *MySQLSessionProvider) RotateGeneration(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
) error {
	if p == nil {
		return codeError(CodeSourceUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := endpoint.Validate(); err != nil {
		return err
	}
	if !validateTLSModeForLoopback(endpoint) {
		return codeError(CodeSourceUnavailable)
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return codeError(CodeSourceUnavailable)
	}
	// Reserve one bounded probe slot in the shared source budget.
	if !p.reserveProbeSlot(endpoint.SourceID) {
		return codeError(CodeConcurrencyLimited)
	}
	probeReleased := false
	releaseProbe := func() {
		if !probeReleased {
			probeReleased = true
			p.releaseProbeSlot(endpoint.SourceID)
		}
	}
	defer releaseProbe()

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	probe, err := p.dial(probeCtx, endpoint, secret)
	if err != nil {
		return codeError(CodeSourceUnavailable)
	}
	// Verify read-only session setup works with the new credentials.
	probeSess := &mysqlExecSession{
		provider:        p,
		pooled:          probe,
		endpoint:        endpoint,
		serverTimeoutMS: 1,
		lastCtx:         probeCtx,
	}
	if err := probeSess.setup(probeCtx); err != nil {
		_ = probeSess.Close()
		closePooledConn(probe)
		return codeError(CodeSourceUnavailable)
	}
	_ = probeSess.Close()
	closePooledConn(probe)

	if p.probePrePublish != nil {
		p.probePrePublish(endpoint)
	}

	return p.publishGeneration(endpoint)
}

// publishGeneration publishes a successfully probed generation with an
// expected-generation CAS: it only succeeds when endpoint.Generation is
// strictly newer than the source's current active generation. A stale or
// concurrent older probe is rejected without closing old in-flight sessions
// or changing the active endpoint. Idle connections from the previous
// generation are closed on success; in-flight old-generation sessions remain
// counted against openLimit until they release.
func (p *MySQLSessionProvider) publishGeneration(endpoint SourceEndpoint) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return codeError(CodeSourceUnavailable)
	}
	st, ok := p.sources[endpoint.SourceID]
	if ok && st.activeGen >= endpoint.Generation {
		return errStaleGeneration
	}
	if !ok {
		st = &mysqlSourceState{}
		p.sources[endpoint.SourceID] = st
	}
	for _, c := range st.idle {
		closePooledConn(c)
		if st.open > 0 {
			st.open--
		}
	}
	st.idle = nil
	st.endpoint = endpoint
	st.activeGen = endpoint.Generation
	return nil
}

// reserveProbeSlot reserves one bounded probe/control connection inside the
// shared physical source budget; at most probeLimit concurrent reserved
// control connections and openLimit total physical connections are allowed.
func (p *MySQLSessionProvider) reserveProbeSlot(sourceID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	st, ok := p.sources[sourceID]
	if !ok {
		st = &mysqlSourceState{}
		p.sources[sourceID] = st
	}
	if p.probeLimit <= 0 {
		p.probeLimit = 1
	}
	if st.probes >= p.probeLimit || st.open >= p.execOpenCap() {
		return false
	}
	st.probes++
	st.open++
	p.recordOpenLocked(st)
	return true
}

func (p *MySQLSessionProvider) releaseProbeSlot(sourceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok {
		if st.probes > 0 {
			st.probes--
		}
		if st.open > 0 {
			st.open--
		}
	}
}

// errObserverControlDeadline marks the controlled observer slot wait ending
// because the internal observer context reached its own deadline. It is an
// internal control signal: Observe maps it to a conservative active result
// only when the caller's context is still alive; ObserveThread keeps the
// fail-closed SOURCE_UNAVAILABLE contract.
var errObserverControlDeadline = errors.New("observer control slot wait deadline")

// observeWithReservation checks whether target thread exists using one
// controlled observer connection reserved inside the source physical budget
// (one reserved slot is kept outside exec/probe capacity so observation
// cannot deadlock waiting for a holder to release). It never takes an
// execution permit and never returns a connection to the execution pool.
func (p *MySQLSessionProvider) observeWithReservation(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
	target ThreadIdentity,
) (bool, error) {
	active, _, err := p.observeWithReservationDetail(ctx, endpoint, secret, target, false)
	return active, err
}

// observeWithReservationDetail is observeWithReservation with optional
// server identity readback. When wantServerUUID is true it also reads
// @@server_uuid on the same independent observer connection so the PG lease
// evidence can bind the exact MySQL server that observed the thread.
func (p *MySQLSessionProvider) observeWithReservationDetail(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
	target ThreadIdentity,
	wantServerUUID bool,
) (bool, string, error) {
	if p == nil {
		return true, "", codeError(CodeSourceUnavailable)
	}
	if err := endpoint.Validate(); err != nil {
		return true, "", codeError(CodeSourceUnavailable)
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return true, "", codeError(CodeSourceUnavailable)
	}
	// Acquire the single controlled observer slot, waiting a bounded time
	// (never unbounded; the observer context carries its own <=750ms
	// deadline). The slot is reserved outside execution capacity so waiting
	// here cannot deadlock against an execution permit holder.
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return true, "", codeError(CodeSourceUnavailable)
		}
		st, ok := p.sources[endpoint.SourceID]
		if !ok {
			st = &mysqlSourceState{}
			p.sources[endpoint.SourceID] = st
		}
		if p.reserveControlLocked(st) {
			p.mu.Unlock()
			break
		}
		p.mu.Unlock()
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return true, "", errObserverControlDeadline
			}
			return true, "", codeError(CodeSourceUnavailable)
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return true, "", errObserverControlDeadline
			}
			return true, "", codeError(CodeSourceUnavailable)
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer p.releaseControlSlot(endpoint.SourceID)

	conn, err := p.dial(ctx, endpoint, secret)
	if err != nil {
		return true, "", codeError(CodeSourceUnavailable)
	}
	defer closePooledConn(conn)
	if conn.raw != nil {
		_ = conn.raw.SetDeadline(deadlineFromContext(ctx, MaxAttemptTotal))
	}
	if err := execWithDriver(ctx, conn.conn, "SET SESSION max_execution_time = 1000"); err != nil {
		return true, "", codeError(CodeSourceUnavailable)
	}
	serverUUID := ""
	if wantServerUUID {
		uuidRows, uerr := queryWithDriver(ctx, conn.conn, "SELECT @@server_uuid", nil)
		if uerr != nil {
			return true, "", codeError(CodeSourceUnavailable)
		}
		destUUID := make([]driver.Value, 1)
		uNext := uuidRows.Next(destUUID)
		_ = uuidRows.Close()
		if uNext != nil {
			return true, "", codeError(CodeSourceUnavailable)
		}
		uuidStr, ok := driverStringValue(destUUID[0])
		if !ok || len(uuidStr) > 128 {
			return true, "", codeError(CodeSourceUnavailable)
		}
		serverUUID = uuidStr
	}
	rows, err := queryWithDriver(ctx, conn.conn,
		"SELECT ID FROM information_schema.PROCESSLIST WHERE ID = ?", []any{target.ConnectionID})
	if err != nil {
		return true, serverUUID, codeError(CodeSourceUnavailable)
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, 1)
	nextErr := rows.Next(dest)
	if errors.Is(nextErr, io.EOF) {
		return false, serverUUID, nil
	}
	if nextErr != nil {
		return true, serverUUID, codeError(CodeSourceUnavailable)
	}
	return true, serverUUID, nil
}

// installTestGeneration seeds the provider's active generation for an endpoint
// without opening a connection (test helper for fresh-provider fixtures).
func (p *MySQLSessionProvider) installTestGeneration(endpoint SourceEndpoint) error {
	if p == nil {
		return codeError(CodeSourceUnavailable)
	}
	if err := endpoint.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st, ok := p.sources[endpoint.SourceID]
	if !ok {
		st = &mysqlSourceState{}
		p.sources[endpoint.SourceID] = st
	}
	st.endpoint = endpoint
	st.activeGen = endpoint.Generation
	return nil
}

// providerPeaks returns the observed physical open peak and local execution
// permit peak (test helper; no credentials/results).
func (p *MySQLSessionProvider) providerPeaks(sourceID string) (openPeak, permitPeak int) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok {
		openPeak = st.maxOpen
	}
	return openPeak, p.peakPermits
}

// Close closes the provider and idle connections. Active sessions close
// themselves; future Open calls fail closed.
func (p *MySQLSessionProvider) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed = true
	var conns []*mysqlPooledConn
	for _, st := range p.sources {
		conns = append(conns, st.idle...)
		st.idle = nil
	}
	p.mu.Unlock()
	for _, c := range conns {
		closePooledConn(c)
	}
	return nil
}

type driverRowsSource struct {
	rows   driver.Rows
	dest   []driver.Value
	row    Row
	err    error
	done   bool
	closed bool
}

func (r *driverRowsSource) Next() bool {
	if r.done || r.closed || r.rows == nil {
		return false
	}
	cols := r.rows.Columns()
	if len(r.dest) != len(cols) {
		r.dest = make([]driver.Value, len(cols))
	} else {
		for i := range r.dest {
			r.dest[i] = nil
		}
	}
	if err := r.rows.Next(r.dest); err != nil {
		if !errors.Is(err, io.EOF) {
			r.err = err
		}
		r.done = true
		r.row = nil
		return false
	}
	row := make(Row, len(r.dest))
	for i, v := range r.dest {
		row[i] = normalizeDriverValue(v)
	}
	r.row = row
	return true
}

func normalizeDriverValue(v driver.Value) any {
	switch x := v.(type) {
	case []byte:
		copied := make([]byte, len(x))
		copy(copied, x)
		return copied
	case time.Time:
		// Keep no-timezone original precision; MySQL DATETIME is timezone-less.
		return x.Format("2006-01-02 15:04:05")
	default:
		return v
	}
}

func (r *driverRowsSource) Row() Row   { return r.row }
func (r *driverRowsSource) Err() error { return r.err }
func (r *driverRowsSource) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.row = nil
	if r.rows != nil {
		return r.rows.Close()
	}
	return nil
}

// execWithDriver executes a non-parameterized statement using the driver's
// context-aware exec interface. Used by internal session control paths.
func execWithDriver(ctx context.Context, conn driver.Conn, stmt string) error {
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		return errors.New("driver missing ExecerContext")
	}
	_, err := execer.ExecContext(ctx, stmt, nil)
	return err
}

// queryWithDriver runs a zero-argument query directly through the driver
// connection (control/metadata probes only).
func queryWithDriver(ctx context.Context, conn driver.Conn, stmt string, args []any) (driver.Rows, error) {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return nil, errors.New("driver missing QueryerContext")
	}
	return queryer.QueryContext(ctx, stmt, execNamed(args))
}

// verifyReadOnlySelectSQL is a defense-in-depth check that only compiled
// read-only SELECT text is sent to the business query path.
func verifyReadOnlySelectSQL(sqlText string) error {
	if !strings.HasPrefix(sqlText, "SELECT ") {
		return codeError(CodePermissionDenied)
	}
	if strings.ContainsAny(sqlText, ";") || strings.Contains(sqlText, "--") ||
		strings.Contains(sqlText, "/*") || strings.Contains(sqlText, "#") {
		return codeError(CodePermissionDenied)
	}
	upper := strings.ToUpper(sqlText)
	for _, word := range []string{
		"ANALYZE", "UNION", "SLEEP", "BENCHMARK", "INTO OUTFILE", "INTO DUMPFILE",
		"FOR UPDATE", "LOCK IN SHARE MODE", "FOR SHARE", "INSERT ", "UPDATE ", "DELETE ",
		"REPLACE ", "DROP ", "ALTER ", "CREATE ", "TRUNCATE",
	} {
		if strings.Contains(upper, word) {
			return codeError(CodePermissionDenied)
		}
	}
	return nil
}

// MySQLTerminationObserver checks whether an execution thread on the
// approved source still exists using a separate connection and the
// source-dedicated account (which must be able to observe its own threads in
// information_schema.PROCESSLIST). It polls briefly so a closing connection
// that has just been canceled is observed as gone.
type MySQLTerminationObserver struct {
	// Provider is the shared bounded session provider whose physical open
	// budget holds the single reserved observer connection. A nil provider
	// denies observation (fail closed: callers quarantine).
	Provider *MySQLSessionProvider
	Secrets  SecretProvider
	Now      NowFunc
	// observeWindow overrides the default 750ms poll/deadline window for
	// deterministic tests in this package; production leaves it zero.
	observeWindow time.Duration
}

func (o *MySQLTerminationObserver) pollWindow() time.Duration {
	if o != nil && o.observeWindow > 0 {
		return o.observeWindow
	}
	return 750 * time.Millisecond
}

// Observe returns true when the identified thread still exists on the server.
// It uses the provider's controlled reservation; observation failure returns
// an error and the caller must treat termination as unverified/quarantine.
func (o *MySQLTerminationObserver) Observe(
	ctx context.Context,
	endpoint SourceEndpoint,
	id ThreadIdentity,
) (bool, error) {
	if o == nil || o.Provider == nil || o.Secrets == nil {
		return true, codeError(CodeSourceUnavailable)
	}
	if id.ConnectionID <= 0 || id.SourceGeneration != endpoint.Generation {
		return true, codeError(CodeSourceUnavailable)
	}
	secret, err := o.Secrets.Resolve(ctx, endpoint.SourceID, endpoint.Generation)
	if err != nil || secret.Username == "" || secret.Generation != endpoint.Generation {
		return true, codeError(CodeSourceUnavailable)
	}
	if ctx.Err() != nil {
		return true, codeError(CodeSourceUnavailable)
	}
	deadline := time.Now().Add(o.pollWindow())
	callerBounded := false
	if d, ok := ctx.Deadline(); ok && !d.After(deadline) {
		deadline = d
		callerBounded = true
	}
	observerCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	hadActive := false
	for {
		if ctx.Err() != nil {
			return true, codeError(CodeSourceUnavailable)
		}
		// Reaching the internal observer deadline before another probe, or
		// while the caller's context is still alive after an active probe,
		// is an unverified observation: report conservative active=true
		// (caller quarantines) instead of a raw SOURCE_UNAVAILABLE error.
		// A caller cancellation or a caller-bounded shorter deadline is never
		// an internal-window success: it stays fail-closed SOURCE_UNAVAILABLE.
		if observerCtx.Err() != nil || !time.Now().Before(deadline) {
			if ctx.Err() != nil || callerBounded {
				return true, codeError(CodeSourceUnavailable)
			}
			return true, nil
		}
		active, err := o.Provider.observeWithReservation(observerCtx, endpoint, secret, id)
		if err != nil {
			if errors.Is(err, errObserverControlDeadline) {
				if ctx.Err() == nil && !callerBounded {
					return true, nil
				}
				return true, codeError(CodeSourceUnavailable)
			}
			if ctx.Err() == nil && !callerBounded && hadActive &&
				errors.Is(observerCtx.Err(), context.DeadlineExceeded) {
				return true, nil
			}
			if ctx.Err() != nil {
				return true, codeError(CodeSourceUnavailable)
			}
			return true, err
		}
		if !active {
			return false, nil
		}
		hadActive = true
		if time.Now().After(deadline) || observerCtx.Err() != nil {
			if ctx.Err() != nil || callerBounded {
				return true, codeError(CodeSourceUnavailable)
			}
			return true, nil
		}
		select {
		case <-ctx.Done():
			return true, codeError(CodeSourceUnavailable)
		case <-observerCtx.Done():
			if ctx.Err() != nil || callerBounded {
				return true, codeError(CodeSourceUnavailable)
			}
			return true, nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// ObserveThread implements PGThreadObserver with the same controlled observer
// reservation and independent connection. The observation binds the server's
// @@server_uuid so the PG lease evidence matches the exact MySQL server.
func (o *MySQLTerminationObserver) ObserveThread(
	ctx context.Context,
	endpoint SourceEndpoint,
	id ThreadIdentity,
) (ThreadObservation, error) {
	if o == nil || o.Provider == nil || o.Secrets == nil {
		return ThreadObservation{}, codeError(CodeSourceUnavailable)
	}
	if id.ConnectionID <= 0 || id.SourceGeneration != endpoint.Generation {
		return ThreadObservation{}, codeError(CodeSourceUnavailable)
	}
	secret, err := o.Secrets.Resolve(ctx, endpoint.SourceID, endpoint.Generation)
	if err != nil || secret.Username == "" || secret.Generation != endpoint.Generation {
		return ThreadObservation{}, codeError(CodeSourceUnavailable)
	}
	nowFn := o.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	deadline := nowFn().Add(750 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	observerCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	makeObservation := func(active bool, serverUUID string) ThreadObservation {
		return ThreadObservation{
			SourceID: endpoint.SourceID, SourceGeneration: endpoint.Generation,
			ServerUUID: serverUUID, ThreadID: id.ConnectionID,
			Active: active, Method: ObserverProcesslist, ObservedAt: nowFn(),
		}
	}
	for {
		active, serverUUID, err := o.Provider.observeWithReservationDetail(
			observerCtx, endpoint, secret, id, true)
		if err != nil {
			if errors.Is(err, errObserverControlDeadline) {
				return ThreadObservation{}, codeError(CodeSourceUnavailable)
			}
			return ThreadObservation{}, err
		}
		if !active || !nowFn().Before(deadline) || observerCtx.Err() != nil {
			return makeObservation(active, serverUUID), nil
		}
		select {
		case <-observerCtx.Done():
			return makeObservation(true, serverUUID), nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// String redacts credentials so accidental formatting never leaks secrets.
func (s SecretMaterial) String() string {
	return fmt.Sprintf("SecretMaterial{Username:<redacted>, Password:<redacted>, Generation:%d}", s.Generation)
}

// GoString redacts credentials for %#v.
func (s SecretMaterial) GoString() string { return s.String() }
