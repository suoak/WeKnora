package businessdata

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Combined synthetic E2E tests use the real PG control plane and the real
// MySQL adapter in one process. They run only when both the synthetic PG DSN
// and the isolated synthetic MySQL service are configured; no production
// service, business data or credentials are involved.

const (
	combinedPGSource = "source-synthetic-1"
	combinedGrantID  = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
)

type combinedExecFixture struct {
	pg         *pgFixture
	exec       *PGExecutor
	provider   *combinedProvider
	observer   *combinedObserver
	admin      *synthAdmin
	serverUUID string
}

// combinedObserver wraps the real MySQLTerminationObserver and can inject an
// unverifiable observation for the unknown-termination scenario.
type combinedObserver struct {
	inner PGThreadObserver
	fail  atomic.Bool
}

func (o *combinedObserver) ObserveThread(
	ctx context.Context,
	endpoint SourceEndpoint,
	id ThreadIdentity,
) (ThreadObservation, error) {
	if o.fail.Load() {
		return ThreadObservation{}, codeError(CodeSourceUnavailable)
	}
	return o.inner.ObserveThread(ctx, endpoint, id)
}

// combinedProvider counts real session opens and optionally intercepts at the
// business Query boundary after dispatch intent, before any SELECT is sent.
type combinedProvider struct {
	inner *MySQLSessionProvider
	opens atomic.Int32
	mu    sync.Mutex
	hook  func(ExecSession, int64)
}

func (p *combinedProvider) setBeforeQuery(fn func(ExecSession, int64)) {
	p.mu.Lock()
	p.hook = fn
	p.mu.Unlock()
}

func (p *combinedProvider) Open(
	ctx context.Context,
	endpoint SourceEndpoint,
	secret SecretMaterial,
	serverTimeoutMS int,
) (ExecSession, error) {
	p.opens.Add(1)
	sess, err := p.inner.Open(ctx, endpoint, secret, serverTimeoutMS)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	hook := p.hook
	p.mu.Unlock()
	if hook == nil {
		return sess, nil
	}
	return &combinedHookSession{ExecSession: sess, beforeQuery: hook}, nil
}

func (p *combinedProvider) Close() error { return p.inner.Close() }

type combinedHookSession struct {
	ExecSession
	beforeQuery func(ExecSession, int64)
}

func (s *combinedHookSession) ArmBusinessSQLDispatch(
	binding SQLLaunchBinding,
	onSent func(SQLDispatchReceipt),
) {
	if arming, ok := s.ExecSession.(SQLDispatchArming); ok {
		arming.ArmBusinessSQLDispatch(binding, onSent)
	}
}

func (s *combinedHookSession) Query(ctx context.Context, sqlText string, args []any) (RowSource, error) {
	if s.beforeQuery != nil {
		s.beforeQuery(s.ExecSession, s.ConnectionID())
	}
	return s.ExecSession.Query(ctx, sqlText, args)
}

// ExecutionServerUUID forwards the real execution connection's server UUID so
// the PGExecutor compares the actual execution identity, not a catalog guess.
func (s *combinedHookSession) ExecutionServerUUID() string {
	if ident, ok := s.ExecSession.(ExecutionServerIdentity); ok {
		return ident.ExecutionServerUUID()
	}
	return ""
}

func (s *combinedHookSession) Release() error {
	if rel, ok := s.ExecSession.(permitReleaser); ok {
		return rel.Release()
	}
	return s.Close()
}

func (s *combinedHookSession) ReleaseConfirmed() error {
	if rel, ok := s.ExecSession.(confirmedReleaser); ok {
		return rel.ReleaseConfirmed()
	}
	return s.Close()
}

type combinedQueryGate struct {
	reached chan int64
	release chan struct{}
	once    sync.Once
}

func newCombinedQueryGate(t *testing.T) *combinedQueryGate {
	t.Helper()
	g := &combinedQueryGate{reached: make(chan int64, 1), release: make(chan struct{})}
	t.Cleanup(g.releaseNow)
	return g
}

func (g *combinedQueryGate) hook(_ ExecSession, connID int64) {
	select {
	case g.reached <- connID:
	default:
	}
	<-g.release
}

func (g *combinedQueryGate) wait(t *testing.T) int64 {
	t.Helper()
	select {
	case connID := <-g.reached:
		return connID
	case <-time.After(5 * time.Second):
		t.Fatal("combined Query gate was not reached")
		return 0
	}
}

func (g *combinedQueryGate) releaseNow() {
	g.once.Do(func() { close(g.release) })
}

func (a *synthAdmin) serverUUID(t *testing.T) string {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), a.conn.conn, "SELECT @@server_uuid", nil)
	if err != nil {
		t.Fatalf("synthetic admin server_uuid query: %s", errCodeOnly(err))
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("synthetic admin server_uuid read: %s", errCodeOnly(err))
	}
	uuid, ok := driverStringValue(dest[0])
	if !ok {
		t.Fatal("synthetic admin server_uuid parse failed")
	}
	return uuid
}

func combinedThreadExists(admin *synthAdmin, connID int64) (bool, error) {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), admin.conn.conn,
		"SELECT ID FROM information_schema.PROCESSLIST WHERE ID = ?", []any{connID})
	if err != nil {
		return false, err
	}
	dest := make([]driver.Value, 1)
	nextErr := rows.Next(dest)
	closeErr := rows.Close()
	if nextErr != nil {
		if errors.Is(nextErr, io.EOF) {
			return false, closeErr
		}
		return false, nextErr
	}
	return true, closeErr
}

func combinedWaitThreadGone(t *testing.T, admin *synthAdmin, connID int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		exists, err := combinedThreadExists(admin, connID)
		if err != nil {
			lastErr = err
		} else if !exists {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("killed synthetic MySQL thread %d disappearance query failed: %s",
			connID, errCodeOnly(lastErr))
	}
	t.Fatalf("killed synthetic MySQL thread %d still present in PROCESSLIST", connID)
}

func combinedSeedPGFieldGrants(t *testing.T, f *pgFixture) {
	t.Helper()
	fields := []struct {
		name     string
		mysql    string
		ordinal  int
		nullable bool
	}{
		{"amount", "decimal", 2, false},
		{"label", "varchar", 3, false},
		{"notes", "text", 4, true},
	}
	for _, fd := range fields {
		if _, err := f.admin.ExecContext(context.Background(), `
INSERT INTO business_data_fields
 (source_id, table_id, field_id, ordinal, physical_name, mysql_type, nullable, encoding)
VALUES ($1, 'sample_table', $2, $3, $2, $4, $5, 'string')`,
			f.sourceID, fd.name, fd.ordinal, fd.mysql, fd.nullable); err != nil {
			t.Fatalf("seed combined PG field %s: %v", fd.name, err)
		}
		if _, err := f.admin.ExecContext(context.Background(), `
INSERT INTO business_data_field_grants
 (grant_id, source_id, table_id, field_id, discover, schema, project, filter,
  "order", "group", "join", aggregate_ops)
VALUES ($1::uuid, $2, 'sample_table', $3, true, true, true, true,
  true, true, true, '["count","min","max"]'::jsonb)`,
			combinedGrantID, f.sourceID, fd.name); err != nil {
			t.Fatalf("seed combined PG field grant %s: %v", fd.name, err)
		}
	}
}

func newCombinedExecFixture(t *testing.T) *combinedExecFixture {
	t.Helper()
	addr, db, roUser, roPass, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
	f := newPGFixture(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	serverUUID := admin.serverUUID(t)
	host, port, err := splitHostPortStrict(addr)
	if err != nil {
		t.Fatalf("synthetic MySQL address invalid")
	}
	if _, err := f.admin.ExecContext(context.Background(), `
UPDATE business_data_sources
SET host = $1, port = $2, database_name = $3, server_uuid = $4
WHERE source_id = $5`, host, port, db, serverUUID, f.sourceID); err != nil {
		t.Fatalf("bind synthetic MySQL source identity: %v", err)
	}
	combinedSeedPGFieldGrants(t, f)

	endpoint := SourceEndpoint{
		SourceID: combinedPGSource, Generation: f.sourceGen, Network: "tcp",
		Address: addr, Database: db,
	}
	secret := SecretMaterial{Username: roUser, Password: roPass, Generation: f.sourceGen}
	secrets := StaticSecretProvider{Secrets: map[string]SecretMaterial{combinedPGSource: secret}}
	prov := NewMySQLSessionProvider(time.Now)
	t.Cleanup(func() { _ = prov.Close() })
	if err := prov.installTestGeneration(endpoint); err != nil {
		t.Fatalf("seed synthetic MySQL generation: %v", err)
	}
	realObserver := &MySQLTerminationObserver{Provider: prov, Secrets: secrets, Now: time.Now}
	observer := &combinedObserver{inner: realObserver}
	provider := &combinedProvider{inner: prov}
	exec := &PGExecutor{
		Control:  f.control,
		Observer: observer,
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			combinedPGSource: endpoint,
		}},
		Secrets:  secrets,
		Sessions: provider,
		Now:      time.Now,
	}
	return &combinedExecFixture{
		pg: f, exec: exec, provider: provider, observer: observer, admin: admin,
		serverUUID: serverUUID,
	}
}

func combinedExecRequest(t *testing.T, f *pgFixture, queryID, eventKey string) PGExecuteRequest {
	t.Helper()
	raw := map[string]any{
		"schema_version": 1,
		"table_id":       "sample_table",
		"select": []any{
			map[string]any{"field": "id"},
			map[string]any{"field": "amount"},
			map[string]any{"field": "label"},
			map[string]any{"field": "notes"},
		},
		"where":    map[string]any{"field": "id", "op": "eq", "value": "1"},
		"order_by": []any{map[string]any{"field": "id", "direction": "desc"}},
		"limit":    10,
	}
	return PGExecuteRequest{
		Inv: f.sealInvocation(t, queryID, eventKey), RequestID: RequestID{Int: 1},
		RawQuery: mustJSON(t, raw),
		Catalog:  syntheticCatalogForMySQL(),
		Grant:    syntheticGrantForMySQL(),
	}
}

func combinedAssertSuccessPayload(t *testing.T, rpcBytes []byte) {
	t.Helper()
	if _, payload, err := parseRPCEnvelope(rpcBytes); err != nil {
		t.Fatalf("combined RPC invalid: %v", err)
	} else if payload["status"] != "succeeded" {
		t.Fatalf("combined payload status=%v want succeeded", payload["status"])
	} else if rows, ok := payload["rows"].([]any); !ok || len(rows) != 1 {
		t.Fatalf("combined payload rows=%v want exactly one row", payload["rows"])
	} else if row, ok := rows[0].([]any); !ok || len(row) != 4 {
		t.Fatalf("combined payload row=%v want four columns", rows[0])
	} else if row[0] != "1" || row[1] != "123.40" || row[2] != "label-1" || row[3] != nil {
		t.Fatalf("combined payload row values=%v", row)
	}
}

type combinedAuditState struct {
	status      string
	code        string
	sqlTemplate string
	fingerprint string
	ended       sql.NullTime
	sqlStarted  sql.NullTime
}

func combinedReadAudit(t *testing.T, f *pgFixture, queryID string) combinedAuditState {
	t.Helper()
	var st combinedAuditState
	if err := f.admin.QueryRow(`
SELECT status, error_code, sql_template, query_fingerprint, ended_at, sql_started_at
FROM business_data_query_logs WHERE query_id = $1`, queryID).
		Scan(&st.status, &st.code, &st.sqlTemplate, &st.fingerprint,
			&st.ended, &st.sqlStarted); err != nil {
		t.Fatalf("read combined audit %s: %v", queryID, err)
	}
	return st
}

func combinedAssertAuditOutbox(t *testing.T, f *pgFixture, queryID, wantStatus, wantCode string) {
	t.Helper()
	st := combinedReadAudit(t, f, queryID)
	if st.status != wantStatus || st.code != wantCode || !st.ended.Valid {
		t.Fatalf("audit status=%q code=%q ended=%v want %q/%q",
			st.status, st.code, st.ended.Valid, wantStatus, wantCode)
	}
	var outboxCount int
	if err := f.admin.QueryRow(
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id = $1`, queryID).
		Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if outboxCount != 1 {
		t.Fatalf("terminal outbox rows=%d want exactly 1", outboxCount)
	}
	var projectionStatus, projectionQuery string
	var projectionSuccess bool
	if err := f.admin.QueryRow(`
SELECT projection->>'status', (projection->>'success')::boolean, projection->>'query_id'
FROM business_data_usage_outbox WHERE query_id = $1`, queryID).
		Scan(&projectionStatus, &projectionSuccess, &projectionQuery); err != nil {
		t.Fatal(err)
	}
	wantSuccess := wantStatus == "succeeded" || wantStatus == "truncated"
	if projectionStatus != wantStatus || projectionQuery != queryID ||
		projectionSuccess != wantSuccess {
		t.Fatalf("outbox projection status=%q success=%v query=%q want %q/%v/%q",
			projectionStatus, projectionSuccess, projectionQuery,
			wantStatus, wantSuccess, queryID)
	}
}

type combinedLeaseRow struct {
	phase         string
	evidenceID    string
	dispatchState string
	serverUUID    string
	reason        string
	terminal      sql.NullTime
	sqlStarted    sql.NullTime
	threadID      sql.NullInt64
	revision      int64
}

func combinedReadLease(t *testing.T, f *pgFixture, queryID string) (combinedLeaseRow, bool) {
	t.Helper()
	var l combinedLeaseRow
	err := f.admin.QueryRow(`
SELECT phase, evidence_id, dispatch_state, server_uuid, quarantine_reason,
       terminal_at, sql_started_at, thread_id, revision
FROM business_data_query_leases WHERE query_id = $1`, queryID).
		Scan(&l.phase, &l.evidenceID, &l.dispatchState, &l.serverUUID, &l.reason,
			&l.terminal, &l.sqlStarted, &l.threadID, &l.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return l, false
	}
	if err != nil {
		t.Fatalf("read combined lease %s: %v", queryID, err)
	}
	return l, true
}

func combinedAssertTerminalLease(
	t *testing.T, l combinedLeaseRow, wantUUID string, wantSQLStarted, wantEvidence bool,
) {
	t.Helper()
	if l.phase != "terminal" || !l.terminal.Valid {
		t.Fatalf("lease phase=%q terminal=%v want terminal", l.phase, l.terminal.Valid)
	}
	if l.dispatchState != "possibly_sent" {
		t.Fatalf("lease dispatch_state=%q want possibly_sent", l.dispatchState)
	}
	if l.serverUUID != wantUUID || !l.threadID.Valid || l.threadID.Int64 <= 0 {
		t.Fatalf("lease bound server=%q thread=%v want %q", l.serverUUID, l.threadID, wantUUID)
	}
	if l.sqlStarted.Valid != wantSQLStarted {
		t.Fatalf("lease sql_started=%v want %v", l.sqlStarted.Valid, wantSQLStarted)
	}
	if (wantEvidence && l.evidenceID == "") || (!wantEvidence && l.evidenceID != "") {
		t.Fatalf("lease evidence_id=%q want evidence=%v", l.evidenceID, wantEvidence)
	}
}

// TestPGMySQLCombinedExecutorDefaultOffWiringFailsClosed documents the
// default-off wiring contract: with no trusted MySQL adapter, source or
// observer port installed, PGExecutor still fails closed with
// SOURCE_UNAVAILABLE before opening any session, records the terminal
// source_error audit/outbox atomically and creates no lease.
func TestPGMySQLCombinedExecutorDefaultOffWiringFailsClosed(t *testing.T) {
	f := newPGFixture(t)
	exec := &PGExecutor{Control: f.control}
	req := pgExecRequest(t, f, "c0000000-0000-0000-0000-000000000001", "evt-combined-default-off")
	res, err := exec.Execute(context.Background(), req)
	if res != nil || err == nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("default-off wiring result=%v err=%v", res, err)
	}
	combinedAssertAuditOutbox(t, f, req.Inv.QueryID(),
		"source_error", string(CodeSourceUnavailable))
	if _, exists := combinedReadLease(t, f, req.Inv.QueryID()); exists {
		t.Fatal("default-off wiring must not create a lease")
	}
}

// TestPGMySQLCombinedExecutorSuccessAndQuota drives one full real PG + MySQL
// Execute: PG BeginAttempt/admission/lease/finalization plus real MySQL
// EXPLAIN/SELECT via the real adapter receipt. A second query verifies the
// terminal lease released the PG quota.
func TestPGMySQLCombinedExecutorSuccessAndQuota(t *testing.T) {
	fx := newCombinedExecFixture(t)
	ctx := context.Background()
	req := combinedExecRequest(t, fx.pg, "c1000000-0000-0000-0000-000000000001", "evt-combined-success-1")
	res, err := fx.exec.Execute(ctx, req)
	if err != nil || res == nil || res.Status != "succeeded" || len(res.RPCBytes) == 0 {
		t.Fatalf("combined Execute result=%v err=%v", res, err)
	}
	combinedAssertSuccessPayload(t, res.RPCBytes)
	combinedAssertAuditOutbox(t, fx.pg, req.Inv.QueryID(), "succeeded", "")
	audit := combinedReadAudit(t, fx.pg, req.Inv.QueryID())
	if audit.fingerprint == "" || audit.sqlTemplate == "" || !audit.sqlStarted.Valid {
		t.Fatalf("success audit incomplete: %+v", audit)
	}
	lease, ok := combinedReadLease(t, fx.pg, req.Inv.QueryID())
	if !ok {
		t.Fatal("combined success lease missing")
	}
	combinedAssertTerminalLease(t, lease, fx.serverUUID, true, false)
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("success MySQL opens=%d want 1", got)
	}
	if got := len(fx.provider.inner.permits); got != 0 {
		t.Fatalf("success retained %d MySQL permits", got)
	}

	req2 := combinedExecRequest(t, fx.pg, "c1000000-0000-0000-0000-000000000002", "evt-combined-success-2")
	res2, err2 := fx.exec.Execute(ctx, req2)
	if err2 != nil || res2 == nil || res2.Status != "succeeded" {
		t.Fatalf("quota-release follow-up result=%v err=%v", res2, err2)
	}
	combinedAssertAuditOutbox(t, fx.pg, req2.Inv.QueryID(), "succeeded", "")
	if got := fx.provider.opens.Load(); got != 2 {
		t.Fatalf("follow-up MySQL opens=%d want 2", got)
	}
	if got := len(fx.provider.inner.permits); got != 0 {
		t.Fatalf("follow-up retained %d MySQL permits", got)
	}
}

// TestPGMySQLCombinedExecutorFinalizeRevocation revokes the PG grant after
// admission/dispatch intent while the real MySQL session is paused before its
// SELECT. The real MySQL query still completes, but Finalize revalidation
// denies delivery with no bytes, writes terminal revoked audit/outbox and
// releases the lease. A later query is denied at admission without opening
// MySQL; restoring the grant admits again.
func TestPGMySQLCombinedExecutorFinalizeRevocation(t *testing.T) {
	fx := newCombinedExecFixture(t)
	ctx := context.Background()
	gate := newCombinedQueryGate(t)
	fx.provider.setBeforeQuery(gate.hook)
	req := combinedExecRequest(t, fx.pg, "c2000000-0000-0000-0000-000000000001", "evt-combined-revoke-1")
	var res *PGExecuteResult
	var err error
	done := make(chan struct{})
	go func() {
		res, err = fx.exec.Execute(ctx, req)
		close(done)
	}()
	_ = gate.wait(t)
	var dispatchState string
	var sqlStarted sql.NullTime
	if qerr := fx.pg.admin.QueryRow(`
SELECT dispatch_state, sql_started_at FROM business_data_query_leases WHERE query_id = $1`,
		req.Inv.QueryID()).Scan(&dispatchState, &sqlStarted); qerr != nil {
		t.Fatal(qerr)
	}
	if dispatchState != "possibly_sent" || sqlStarted.Valid {
		t.Fatalf("pre-SELECT lease dispatch=%q sql_started=%v", dispatchState, sqlStarted.Valid)
	}
	if _, rerr := fx.pg.admin.ExecContext(ctx, `
UPDATE business_data_grants SET revoked_at = clock_timestamp()
WHERE source_id = $1 AND user_id = $2 AND table_id = 'sample_table'`,
		fx.pg.sourceID, fx.pg.userID); rerr != nil {
		t.Fatal(rerr)
	}
	gate.releaseNow()
	<-done
	if res != nil || err == nil || CodeOf(err) != CodeRevokedBeforeReturn {
		t.Fatalf("revoked finalize result=%v err=%v", res, err)
	}
	combinedAssertAuditOutbox(t, fx.pg, req.Inv.QueryID(),
		"revoked_before_return", string(CodeRevokedBeforeReturn))
	audit := combinedReadAudit(t, fx.pg, req.Inv.QueryID())
	if !audit.sqlStarted.Valid || audit.sqlTemplate == "" {
		t.Fatalf("revoked audit must retain dispatched SQL metadata: %+v", audit)
	}
	lease, ok := combinedReadLease(t, fx.pg, req.Inv.QueryID())
	if !ok {
		t.Fatal("revoked lease missing")
	}
	combinedAssertTerminalLease(t, lease, fx.serverUUID, true, false)
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("revoked query MySQL opens=%d want 1", got)
	}
	if got := len(fx.provider.inner.permits); got != 0 {
		t.Fatalf("revoked query retained %d MySQL permits", got)
	}

	fx.provider.setBeforeQuery(nil)
	reqDenied := combinedExecRequest(t, fx.pg,
		"c2000000-0000-0000-0000-000000000002", "evt-combined-revoke-2")
	resDenied, errDenied := fx.exec.Execute(ctx, reqDenied)
	if resDenied != nil || errDenied == nil || CodeOf(errDenied) != CodePermissionDenied {
		t.Fatalf("post-revoke admission result=%v err=%v", resDenied, errDenied)
	}
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("revoked admission opened MySQL: opens=%d want 1", got)
	}
	combinedAssertAuditOutbox(t, fx.pg, reqDenied.Inv.QueryID(),
		"denied", string(CodePermissionDenied))
	if _, exists := combinedReadLease(t, fx.pg, reqDenied.Inv.QueryID()); exists {
		t.Fatal("admission-denied attempt must not create a lease")
	}

	if _, rerr := fx.pg.admin.ExecContext(ctx, `
UPDATE business_data_grants SET revoked_at = NULL
WHERE source_id = $1 AND user_id = $2 AND table_id = 'sample_table'`,
		fx.pg.sourceID, fx.pg.userID); rerr != nil {
		t.Fatal(rerr)
	}
	reqOK := combinedExecRequest(t, fx.pg,
		"c2000000-0000-0000-0000-000000000003", "evt-combined-revoke-3")
	resOK, errOK := fx.exec.Execute(ctx, reqOK)
	if errOK != nil || resOK == nil || resOK.Status != "succeeded" {
		t.Fatalf("restored grant result=%v err=%v", resOK, errOK)
	}
	combinedAssertAuditOutbox(t, fx.pg, reqOK.Inv.QueryID(), "succeeded", "")
	if got := fx.provider.opens.Load(); got != 2 {
		t.Fatalf("restored grant MySQL opens=%d want 2", got)
	}
}

// TestPGMySQLCombinedExecutorQuotaConcurrency holds the first real query at
// its dispatch boundary while a second same-user Execute is rejected by the
// PG concurrency quota without opening MySQL. Releasing the first query
// completes it and frees the quota for a third real query.
func TestPGMySQLCombinedExecutorQuotaConcurrency(t *testing.T) {
	fx := newCombinedExecFixture(t)
	ctx := context.Background()
	gate := newCombinedQueryGate(t)
	fx.provider.setBeforeQuery(gate.hook)
	req1 := combinedExecRequest(t, fx.pg, "c3000000-0000-0000-0000-000000000001", "evt-combined-quota-1")
	var res1 *PGExecuteResult
	var err1 error
	done := make(chan struct{})
	go func() {
		res1, err1 = fx.exec.Execute(ctx, req1)
		close(done)
	}()
	_ = gate.wait(t)

	req2 := combinedExecRequest(t, fx.pg, "c3000000-0000-0000-0000-000000000002", "evt-combined-quota-2")
	res2, err2 := fx.exec.Execute(ctx, req2)
	if res2 != nil || err2 == nil || CodeOf(err2) != CodeConcurrencyLimited {
		t.Fatalf("concurrency-limited result=%v err=%v", res2, err2)
	}
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("concurrency-limited attempt opened MySQL: opens=%d want 1", got)
	}
	combinedAssertAuditOutbox(t, fx.pg, req2.Inv.QueryID(),
		"concurrency_limited", string(CodeConcurrencyLimited))
	if _, exists := combinedReadLease(t, fx.pg, req2.Inv.QueryID()); exists {
		t.Fatal("concurrency-limited attempt must not create a lease")
	}

	gate.releaseNow()
	<-done
	if err1 != nil || res1 == nil || res1.Status != "succeeded" {
		t.Fatalf("paused first query result=%v err=%v", res1, err1)
	}
	combinedAssertSuccessPayload(t, res1.RPCBytes)
	combinedAssertAuditOutbox(t, fx.pg, req1.Inv.QueryID(), "succeeded", "")
	lease1, ok := combinedReadLease(t, fx.pg, req1.Inv.QueryID())
	if !ok {
		t.Fatal("first query lease missing")
	}
	combinedAssertTerminalLease(t, lease1, fx.serverUUID, true, false)
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("first query MySQL opens=%d want 1", got)
	}
	if got := len(fx.provider.inner.permits); got != 0 {
		t.Fatalf("first query retained %d MySQL permits", got)
	}

	fx.provider.setBeforeQuery(nil)
	req3 := combinedExecRequest(t, fx.pg, "c3000000-0000-0000-0000-000000000003", "evt-combined-quota-3")
	res3, err3 := fx.exec.Execute(ctx, req3)
	if err3 != nil || res3 == nil || res3.Status != "succeeded" {
		t.Fatalf("post-terminal quota query result=%v err=%v", res3, err3)
	}
	combinedAssertAuditOutbox(t, fx.pg, req3.Inv.QueryID(), "succeeded", "")
	if got := fx.provider.opens.Load(); got != 2 {
		t.Fatalf("post-terminal MySQL opens=%d want 2", got)
	}
	var active, starts, outboxTotal int
	if err := fx.pg.admin.QueryRow(
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).
		Scan(&active); err != nil {
		t.Fatal(err)
	}
	if err := fx.pg.admin.QueryRow(`SELECT count(*) FROM business_data_query_starts`).
		Scan(&starts); err != nil {
		t.Fatal(err)
	}
	if err := fx.pg.admin.QueryRow(`SELECT count(*) FROM business_data_usage_outbox`).
		Scan(&outboxTotal); err != nil {
		t.Fatal(err)
	}
	if active != 0 || starts != 2 || outboxTotal != 3 {
		t.Fatalf("quota closure active=%d starts=%d outbox=%d want 0/2/3",
			active, starts, outboxTotal)
	}
}

func combinedPausedKill(t *testing.T, fx *combinedExecFixture, req PGExecuteRequest) error {
	t.Helper()
	ctx := context.Background()
	addr, db, roUser, roPass, _, _, _, _ := syntheticMySQLConfig(t)
	gate := newCombinedQueryGate(t)
	fx.provider.setBeforeQuery(gate.hook)
	var res *PGExecuteResult
	var execErr error
	done := make(chan struct{})
	go func() {
		res, execErr = fx.exec.Execute(ctx, req)
		close(done)
	}()
	connID := gate.wait(t)
	// KILL from the same read-only account (own connection) is permitted
	// without extra server privileges; a different account would need
	// CONNECTION_ADMIN on the synthetic MySQL service.
	killer, kerr := dialSyntheticDirect(addr, db, roUser, roPass)
	if kerr != nil {
		t.Fatalf("synthetic read-only killer connect failed: %s", errCodeOnly(kerr))
	}
	if kerr := execWithDriver(context.Background(), killer.conn,
		"KILL "+strconv.FormatInt(connID, 10)); kerr != nil {
		closePooledConn(killer)
		t.Fatalf("synthetic read-only KILL failed: %s", errCodeOnly(kerr))
	}
	closePooledConn(killer)
	combinedWaitThreadGone(t, fx.admin, connID)
	gate.releaseNow()
	<-done
	if res != nil {
		t.Fatalf("killed query returned bytes: %+v", res)
	}
	if execErr == nil {
		t.Fatal("killed query unexpectedly succeeded")
	}
	code := CodeOf(execErr)
	if code != CodeSourceUnavailable && code != CodeTimedOut {
		t.Fatalf("killed query code=%q want source_unavailable/timed_out", code)
	}
	return execErr
}

// TestPGMySQLCombinedExecutorConfirmedTermination kills the real MySQL
// connection while the executor is paused after dispatch intent. The real
// MySQLTerminationObserver observes the thread inactive with the real
// @@server_uuid, PG persists bound evidence and terminalizes the lease, and
// the terminal audit/outbox close without releasing bytes.
func TestPGMySQLCombinedExecutorConfirmedTermination(t *testing.T) {
	fx := newCombinedExecFixture(t)
	ctx := context.Background()
	req := combinedExecRequest(t, fx.pg, "c4000000-0000-0000-0000-000000000001", "evt-combined-kill-1")
	err := combinedPausedKill(t, fx, req)
	code := CodeOf(err)
	combinedAssertAuditOutbox(t, fx.pg, req.Inv.QueryID(), fixedCodeToAuditStatus(code), string(code))
	audit := combinedReadAudit(t, fx.pg, req.Inv.QueryID())
	if audit.sqlStarted.Valid {
		t.Fatalf("failed Query must not record adapter receipt: %+v", audit.sqlStarted)
	}
	lease, ok := combinedReadLease(t, fx.pg, req.Inv.QueryID())
	if !ok {
		t.Fatal("killed query lease missing")
	}
	combinedAssertTerminalLease(t, lease, fx.serverUUID, false, true)
	if got := len(fx.provider.inner.permits); got != 0 {
		t.Fatalf("confirmed termination retained %d MySQL permits", got)
	}
	fx.provider.setBeforeQuery(nil)
	req2 := combinedExecRequest(t, fx.pg, "c4000000-0000-0000-0000-000000000002", "evt-combined-kill-2")
	res2, err2 := fx.exec.Execute(ctx, req2)
	if err2 != nil || res2 == nil || res2.Status != "succeeded" {
		t.Fatalf("post-confirm query result=%v err=%v", res2, err2)
	}
	combinedAssertAuditOutbox(t, fx.pg, req2.Inv.QueryID(), "succeeded", "")
}

// TestPGMySQLCombinedExecutorUnknownQuarantine kills the real MySQL
// connection after dispatch intent while the observer is made unverifiable.
// Termination cannot be confirmed, so the PG lease stays quarantined, quota
// is retained (the next same-user query is concurrency-limited with no MySQL
// open), while terminal audit/outbox are still recorded atomically.
func TestPGMySQLCombinedExecutorUnknownQuarantine(t *testing.T) {
	fx := newCombinedExecFixture(t)
	ctx := context.Background()
	fx.observer.fail.Store(true)
	req := combinedExecRequest(t, fx.pg, "c5000000-0000-0000-0000-000000000001", "evt-combined-quarantine-1")
	err := combinedPausedKill(t, fx, req)
	code := CodeOf(err)
	combinedAssertAuditOutbox(t, fx.pg, req.Inv.QueryID(), fixedCodeToAuditStatus(code), string(code))
	audit := combinedReadAudit(t, fx.pg, req.Inv.QueryID())
	if audit.sqlStarted.Valid {
		t.Fatalf("unconfirmed Query must not record adapter receipt: %+v", audit.sqlStarted)
	}
	lease, ok := combinedReadLease(t, fx.pg, req.Inv.QueryID())
	if !ok {
		t.Fatal("quarantined query lease missing")
	}
	if lease.phase != "quarantined" || lease.terminal.Valid || lease.evidenceID != "" ||
		lease.dispatchState != "possibly_sent" || lease.serverUUID != fx.serverUUID ||
		!lease.threadID.Valid || lease.threadID.Int64 <= 0 || lease.sqlStarted.Valid {
		t.Fatalf("unknown termination lease unexpected: %+v", lease)
	}
	if lease.reason != string(CodeSourceUnavailable) {
		t.Fatalf("quarantine reason=%q want %q", lease.reason, CodeSourceUnavailable)
	}
	if got := len(fx.provider.inner.permits); got != 1 {
		t.Fatalf("quarantined session must retain 1 MySQL permit, got %d", got)
	}

	fx.provider.setBeforeQuery(nil)
	req2 := combinedExecRequest(t, fx.pg, "c5000000-0000-0000-0000-000000000002", "evt-combined-quarantine-2")
	res2, err2 := fx.exec.Execute(ctx, req2)
	if res2 != nil || err2 == nil || CodeOf(err2) != CodeConcurrencyLimited {
		t.Fatalf("post-quarantine quota result=%v err=%v", res2, err2)
	}
	if got := fx.provider.opens.Load(); got != 1 {
		t.Fatalf("quarantined quota attempt opened MySQL: opens=%d want 1", got)
	}
	combinedAssertAuditOutbox(t, fx.pg, req2.Inv.QueryID(),
		"concurrency_limited", string(CodeConcurrencyLimited))
	if _, exists := combinedReadLease(t, fx.pg, req2.Inv.QueryID()); exists {
		t.Fatal("quarantined quota attempt must not create a lease")
	}
	var active int
	if qerr := fx.pg.admin.QueryRow(
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).
		Scan(&active); qerr != nil {
		t.Fatal(qerr)
	}
	if active != 1 {
		t.Fatalf("quarantined active leases=%d want 1", active)
	}
}
