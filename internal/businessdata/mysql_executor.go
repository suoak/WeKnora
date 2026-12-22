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
	now        NowFunc
	permits    chan struct{}
	mu         sync.Mutex
	closed     bool
	sources    map[string]*mysqlSourceState
	observer   NowFunc
	permitCap  int
	openLimit  int
	idleLimit  int
	dialTimout time.Duration
}

type mysqlSourceState struct {
	endpoint  SourceEndpoint
	secret    SecretMaterial // never logged or returned
	activeGen int64
	idle      []*mysqlPooledConn
	open      int
}

type mysqlPooledConn struct {
	conn       driver.Conn
	raw        net.Conn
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
		now:        now,
		permits:    make(chan struct{}, DefaultMaxConcurrentQueries),
		sources:    make(map[string]*mysqlSourceState),
		permitCap:  DefaultMaxConcurrentQueries,
		openLimit:  DefaultMaxOpenConnections,
		idleLimit:  DefaultMaxIdleConnections,
		dialTimout: 2 * time.Second,
	}
}

func (p *MySQLSessionProvider) effNow() time.Time {
	if p != nil && p.now != nil {
		return p.now()
	}
	return time.Now()
}

// Open acquires one shared local permit, reuses an idle generation-matching
// connection or dials a new bounded connection, configures the read-only
// session and positive server timeout, verifies the readback and starts a
// read-only transaction. Any failure releases the permit and connection.
func (p *MySQLSessionProvider) Open(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
	serverTimeoutMS int,
) (ExecSession, error) {
	if p == nil {
		return nil, codeError(CodeSourceUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := endpoint.Validate(); err != nil {
		return nil, err
	}
	if !validateTLSModeForLoopback(endpoint) {
		return nil, codeError(CodeSourceUnavailable)
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return nil, codeError(CodeSourceUnavailable)
	}
	if serverTimeoutMS < 1 || serverTimeoutMS > MaxServerTimeoutMS {
		return nil, codeError(CodeTimedOut)
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, codeError(CodeTimedOut)
		}
		return nil, codeError(CodeCanceled)
	}

	// Shared execution permit across all sources and generations. No local
	// waiting queue: saturated permits fail immediately.
	select {
	case p.permits <- struct{}{}:
	default:
		return nil, codeError(CodeConcurrencyLimited)
	}
	releasePermit := func() {
		select {
		case <-p.permits:
		default:
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		releasePermit()
		return nil, codeError(CodeSourceUnavailable)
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
		return nil, codeError(CodeSourceUnavailable)
	}
	pooled := p.takeIdleLocked(st, endpoint.Generation)
	if pooled == nil {
		st = p.ensureOpenSlotLocked(st, endpoint)
		if st == nil {
			p.mu.Unlock()
			releasePermit()
			return nil, codeError(CodeConcurrencyLimited)
		}
	}
	p.mu.Unlock()

	if pooled == nil {
		newPooled, err := p.dial(ctx, endpoint, secret)
		if err != nil {
			p.decrementOpen(endpoint.SourceID)
			releasePermit()
			return nil, codeError(CodeSourceUnavailable)
		}
		pooled = newPooled
	}

	sess := &mysqlExecSession{
		provider:        p,
		pooled:          pooled,
		endpoint:        endpoint,
		serverTimeoutMS: serverTimeoutMS,
		lastCtx:         ctx,
	}
	if err := sess.setup(ctx); err != nil {
		sess.forceClose()
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		sess.forceClose()
		return nil, codeError(CodeSourceUnavailable)
	}
	p.mu.Unlock()
	return sess, nil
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

// ensureOpenSlotLocked enforces the physical open limit. It refuses when the
// source is already at the open cap; callers close idle connections first
// through takeIdleLocked/LRU style only from non-active generations. It
// requires p.mu held.
func (p *MySQLSessionProvider) ensureOpenSlotLocked(st *mysqlSourceState, endpoint SourceEndpoint) *mysqlSourceState {
	if st.open >= p.openLimit {
		return nil
	}
	if endpoint.SourceID == "" {
		return nil
	}
	st.open++
	return st
}

func (p *MySQLSessionProvider) decrementOpen(sourceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok && st.open > 0 {
		st.open--
	}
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
	return &mysqlPooledConn{conn: conn, raw: raw, generation: endpoint.Generation}, nil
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
	tx              driver.Tx
	currentRows     *driverRowsSource
	lastCtx         context.Context
	broken          bool
	closed          bool
	mu              sync.Mutex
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
		"SELECT @@session.transaction_read_only, @@session.max_execution_time, CONNECTION_ID()", nil)
	if err != nil {
		return classifySetupError(ctx, err)
	}
	dest := make([]driver.Value, 3)
	nextErr := rows.Next(dest)
	_ = rows.Close()
	if nextErr != nil {
		return codeError(CodeSourceUnavailable)
	}
	readOnly, ok1 := driverInt64(dest[0])
	maxExec, ok2 := driverInt64(dest[1])
	connID, ok3 := driverInt64(dest[2])
	if !ok1 || !ok2 || !ok3 || readOnly != 1 || maxExec != int64(s.serverTimeoutMS) || connID <= 0 {
		return codeError(CodeSourceUnavailable)
	}
	s.connID = connID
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
		var extra []driver.Value = make([]driver.Value, len(cols))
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
	src := &driverRowsSource{rows: rows}
	s.currentRows = src
	return src, nil
}

func (s *mysqlExecSession) ConnectionID() int64 { return s.connID }

// Close releases the current row stream, rolls back the read-only
// transaction and returns the connection to the bounded idle pool only on a
// clean, non-canceled close within the same generation; otherwise it closes
// the physical connection and releases the shared permit.
func (s *mysqlExecSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.currentRows != nil {
		if err := s.currentRows.Close(); err != nil {
			s.broken = true
		}
		s.currentRows = nil
	}
	if s.lastCtx != nil && s.lastCtx.Err() != nil {
		s.broken = true
	}
	if s.tx != nil {
		if err := s.tx.Rollback(); err != nil {
			s.broken = true
		}
		s.tx = nil
	}
	s.provider.releaseSession(s)
	return nil
}

// forceClose closes a session that failed during Open without returning the
// physical connection to the idle pool.
func (s *mysqlExecSession) forceClose() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.broken = true
	if s.tx != nil {
		_ = s.tx.Rollback()
		s.tx = nil
	}
	s.mu.Unlock()
	s.provider.releaseSession(s)
}

func (p *MySQLSessionProvider) releaseSession(s *mysqlExecSession) {
	pooled := s.pooled
	if pooled == nil {
		return
	}
	s.pooled = nil
	p.mu.Lock()
	if p.closed {
		pooled.broken = true
	}
	st := p.sources[s.endpoint.SourceID]
	if st == nil || pooled.broken || s.broken || pooled.generation != st.activeGen {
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

// RotateGeneration probes a new credential/generation on a fresh bounded
// connection and switches the active configuration only when the probe
// succeeds. A failed probe leaves the existing endpoint/secret/idle pool
// untouched. Old idle connections are closed on success; in-flight sessions
// finish and release their permits.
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
	// Probe on a fresh connection with the new secret; never touches old pool.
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
		if probeSess.tx != nil {
			_ = probeSess.tx.Rollback()
		}
		closePooledConn(probe)
		return codeError(CodeSourceUnavailable)
	}
	if probeSess.tx != nil {
		_ = probeSess.tx.Rollback()
	}
	closePooledConn(probe)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return codeError(CodeSourceUnavailable)
	}
	st, ok := p.sources[endpoint.SourceID]
	if !ok {
		st = &mysqlSourceState{}
		p.sources[endpoint.SourceID] = st
	}
	// Close idle connections from the previous generation.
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

// poolStats is a test-only snapshot of physical pool accounting.
func (p *MySQLSessionProvider) poolStats(sourceID string) (open, idle, activePermits int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.sources[sourceID]; ok {
		open = st.open
		idle = len(st.idle)
	}
	return open, idle, len(p.permits)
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
		for _, c := range st.idle {
			conns = append(conns, c)
		}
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
	Sources SourceConfigProvider
	Secrets SecretProvider
	Now     NowFunc
}

// Observe returns true when the identified thread still exists on the server.
func (o *MySQLTerminationObserver) Observe(
	ctx context.Context,
	endpoint SourceEndpoint,
	id ThreadIdentity,
) (bool, error) {
	if o == nil || o.Sources == nil || o.Secrets == nil {
		return true, codeError(CodeSourceUnavailable)
	}
	if id.ConnectionID <= 0 || id.SourceGeneration != endpoint.Generation {
		return true, codeError(CodeSourceUnavailable)
	}
	secret, err := o.Secrets.Resolve(ctx, endpoint.SourceID, endpoint.Generation)
	if err != nil || secret.Username == "" || secret.Generation != endpoint.Generation {
		return true, codeError(CodeSourceUnavailable)
	}
	deadline := time.Now().Add(750 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	observerCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	prov := NewMySQLSessionProvider(o.Now)
	defer prov.Close()
	// Use a dedicated observer pool with its own single connection; it does
	// not share the execution permit pool or the executing connection.
	sess, err := prov.Open(observerCtx, endpoint, secret, 1000)
	if err != nil {
		return true, codeError(CodeSourceUnavailable)
	}
	defer sess.Close()
	queryer, ok := sess.(*mysqlExecSession)
	if !ok {
		return true, codeError(CodeSourceUnavailable)
	}
	// The observer connection itself is not the target thread.
	if queryer.ConnectionID() == id.ConnectionID {
		return true, codeError(CodeSourceUnavailable)
	}
	for {
		active, err := observerThreadExists(observerCtx, queryer, id.ConnectionID)
		if err != nil {
			return true, codeError(CodeSourceUnavailable)
		}
		if !active {
			return false, nil
		}
		if time.Now().After(deadline) || observerCtx.Err() != nil {
			return true, nil
		}
		select {
		case <-observerCtx.Done():
			return true, nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func observerThreadExists(ctx context.Context, sess *mysqlExecSession, connID int64) (bool, error) {
	rows, err := sess.queryDriver(ctx,
		"SELECT ID FROM information_schema.PROCESSLIST WHERE ID = ?", []any{connID})
	if err != nil {
		return true, err
	}
	defer rows.Close()
	dest := make([]driver.Value, 1)
	err = rows.Next(dest)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return true, nil
}

// String redacts credentials so accidental formatting never leaks secrets.
func (s SecretMaterial) String() string {
	return fmt.Sprintf("SecretMaterial{Username:<redacted>, Password:<redacted>, Generation:%d}", s.Generation)
}

// GoString redacts credentials for %#v.
func (s SecretMaterial) GoString() string { return s.String() }
