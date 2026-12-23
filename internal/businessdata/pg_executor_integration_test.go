package businessdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// End-to-end PGExecutor tests against real synthetic PostgreSQL. These tests
// exercise Execute (BeginAttempt + decode/compile + admit + session open +
// SQL receipt + Finalize) rather than hand-building AdmissionInput. MySQL
// session, secret and observer are deterministic in-memory fakes; all
// admission/audit/outbox/lease state is real PG rows.

type pgTestSession struct {
	connID      int64
	serverUUID  string
	plan        []byte
	rows        *pgTestRowSource
	querySQL    string
	queryErr    error
	explainErr  error
	armErr      error
	closed      bool
	armed       bool
	binding     SQLLaunchBinding
	hook        func(SQLDispatchReceipt)
	emitReceipt bool
	onQuery     func()
	onArm       func()
	closeErr    error
}

type pgTestRowSource struct {
	rows   []Row
	idx    int
	err    error
	onNext func()
}

func (s *pgTestRowSource) Next() bool {
	if s.onNext != nil {
		cb := s.onNext
		s.onNext = nil
		cb()
	}
	if s.idx >= len(s.rows) {
		return false
	}
	s.idx++
	return true
}
func (s *pgTestRowSource) Row() Row     { return s.rows[s.idx-1] }
func (s *pgTestRowSource) Err() error   { return s.err }
func (s *pgTestRowSource) Close() error { return nil }

func (s *pgTestSession) ArmBusinessSQLDispatch(b SQLLaunchBinding, onSent func(SQLDispatchReceipt)) {
	s.armed = true
	s.binding = b
	s.hook = onSent
	if s.onArm != nil {
		s.onArm()
	}
}

func (s *pgTestSession) Explain(_ context.Context, _ string, _ []any) ([]byte, error) {
	if s.explainErr != nil {
		return nil, s.explainErr
	}
	if s.plan != nil {
		return s.plan, nil
	}
	return executorTestPlan(1, 10), nil
}

func (s *pgTestSession) ArmTimeout(_ context.Context, _ int) error { return s.armErr }

func (s *pgTestSession) Query(_ context.Context, sqlText string, _ []any) (RowSource, error) {
	s.querySQL = sqlText
	if s.onQuery != nil {
		s.onQuery()
	}
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	if s.emitReceipt && s.hook != nil {
		s.hook(SQLDispatchReceipt{
			issued: true, queryID: s.binding.queryID,
			token: s.binding.token, nonce: s.binding.nonce,
		})
	}
	if s.rows != nil {
		return s.rows, nil
	}
	return &pgTestRowSource{rows: []Row{{int64(1)}}}, nil
}

func (s *pgTestSession) ConnectionID() int64 { return s.connID }

func (s *pgTestSession) ExecutionServerUUID() string { return s.serverUUID }

func (s *pgTestSession) Close() error {
	s.closed = true
	return s.closeErr
}

func (s *pgTestSession) Release() error {
	s.closed = true
	return nil
}

func (s *pgTestSession) ReleaseConfirmed() error {
	return nil
}

// typedNilPGTestSession is used to exercise typed-nil ExecSession safety.
type typedNilPGTestSession struct{}

func (s *typedNilPGTestSession) Explain(context.Context, string, []any) ([]byte, error) {
	panic("typed-nil session method called")
}

func (s *typedNilPGTestSession) ArmTimeout(context.Context, int) error {
	panic("typed-nil session method called")
}

func (s *typedNilPGTestSession) Query(context.Context, string, []any) (RowSource, error) {
	panic("typed-nil session method called")
}

func (s *typedNilPGTestSession) ConnectionID() int64 {
	panic("typed-nil session method called")
}

func (s *typedNilPGTestSession) Close() error {
	panic("typed-nil session method called")
}

type pgTestSessionProvider struct {
	session     pgTestSession
	typedNil    bool
	openErr     error
	openCalls   int
	lastEP      SourceEndpoint
	lastTimeout int
	override    ExecSession
}

func (p *pgTestSessionProvider) Open(_ context.Context, ep SourceEndpoint, _ SecretMaterial,
	ms int,
) (ExecSession, error) {
	p.openCalls++
	p.lastEP = ep
	p.lastTimeout = ms
	if p.override != nil {
		return p.override, nil
	}
	if p.typedNil {
		var nilSess *typedNilPGTestSession
		return nilSess, nil
	}
	if p.openErr != nil {
		return nil, p.openErr
	}
	return &p.session, nil
}
func (p *pgTestSessionProvider) Close() error { return nil }

type pgTestObserver struct {
	fixture *pgFixture
	active  bool
	err     error
	calls   int
	last    ThreadIdentity
	lastEP  SourceEndpoint
	mutate  func(*ThreadObservation)
}

func (o *pgTestObserver) ObserveThread(_ context.Context, endpoint SourceEndpoint,
	id ThreadIdentity,
) (ThreadObservation, error) {
	o.calls++
	o.last = id
	o.lastEP = endpoint
	if o.err != nil {
		return ThreadObservation{}, o.err
	}
	observation := ThreadObservation{
		SourceID: endpoint.SourceID, SourceGeneration: endpoint.Generation,
		ServerUUID: o.fixture.sourceUUID, ThreadID: id.ConnectionID,
		Active: o.active, Method: ObserverProcesslist, ObservedAt: time.Now(),
	}
	if o.mutate != nil {
		o.mutate(&observation)
	}
	return observation, nil
}

// newPGExecutorFixture builds a real PG fixture plus PGExecutor with fake
// session/observer. emitReceipt defaults true (adapter proof); tests override.
func newPGExecutorFixture(t *testing.T) (*pgFixture, *PGExecutor, *pgTestSessionProvider, *pgTestObserver) {
	t.Helper()
	f := newPGFixture(t)
	sessProv := &pgTestSessionProvider{
		session: pgTestSession{connID: 77, emitReceipt: true, serverUUID: f.sourceUUID},
	}
	obs := &pgTestObserver{fixture: f}
	exec := &PGExecutor{
		Control:  f.control,
		Observer: obs,
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			"source-synthetic-1": {
				SourceID: "source-synthetic-1", Generation: 3, Network: "tcp",
				Address: "127.0.0.1:3306", Database: "synth",
			},
		}},
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {
				Username: "synthetic-readonly", Password: "synthetic-pass", Generation: 3,
			},
		}},
		Sessions: sessProv,
		Now:      time.Now,
	}
	return f, exec, sessProv, obs
}

func pgExecRequest(t *testing.T, f *pgFixture, queryID, eventKey string) PGExecuteRequest {
	t.Helper()
	return PGExecuteRequest{
		Inv:       f.sealInvocation(t, queryID, eventKey),
		RequestID: RequestID{Int: 1},
		RawQuery:  mustJSON(t, sampleQuery(nil)),
		Catalog:   syntheticCatalog(),
		Grant:     syntheticGrant(),
	}
}

func (f *pgFixture) sealInvocationEntry(
	t *testing.T, queryID, eventKey string, entry EntryPoint,
) *VerifiedInvocation {
	t.Helper()
	decoded, err := hex.DecodeString(f.keyHash)
	if err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	copy(hash[:], decoded)
	inv, err := SealVerifiedInvocation(PrincipalBinding{
		UserID:           f.userID,
		KeyID:            f.keyID,
		ExpectedKeyHash:  hash,
		EntryPoint:       entry,
		ToolName:         ToolQueryBusinessData,
		QueryID:          queryID,
		EventKey:         eventKey,
		TraceID:          "trace-" + queryID,
		AbsoluteDeadline: time.Now().Add(4 * time.Second),
		ClientName:       "synthetic-client",
		ClientVersion:    "1.0",
		ClientSource:     "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func pgAuditStatus(t *testing.T, f *pgFixture, queryID string) string {
	t.Helper()
	var status string
	if err := f.admin.QueryRow(`SELECT status FROM business_data_query_logs WHERE query_id=$1`,
		queryID).Scan(&status); err != nil {
		t.Fatalf("query audit status: %v", err)
	}
	return status
}

// TestPG8ExecutorEndToEndSuccess exercises the real PGExecutor.Execute path:
// BeginAttempt -> compile -> admit -> open -> adapter receipt -> Finalize.
func TestPG8ExecutorEndToEndSuccess(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111111", "evt-exec-success")

	res, err := exec.Execute(ctx, req)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if res.Status != "succeeded" || res.QueryID != req.Inv.QueryID() || len(res.RPCBytes) == 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if _, payload, perr := parseRPCEnvelope(res.RPCBytes); perr != nil {
		t.Fatalf("result RPC invalid: %v", perr)
	} else if payload["status"] != "succeeded" {
		t.Fatalf("payload status mismatch: %v", payload["status"])
	}
	if sessProv.openCalls != 1 || sessProv.session.querySQL == "" {
		t.Fatalf("session not used: openCalls=%d querySQL=%q", sessProv.openCalls, sessProv.session.querySQL)
	}
	if !sessProv.session.armed {
		t.Fatalf("session was not armed with a launch binding")
	}
	if auditStatus := pgAuditStatus(t, f, req.Inv.QueryID()); auditStatus != "succeeded" {
		t.Fatalf("audit status=%q want succeeded", auditStatus)
	}
	var outbox int
	var sqlStarted sql.NullTime
	var auditSQLStarted sql.NullTime
	var leasePhase string
	if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("outbox rows=%d want 1", outbox)
	}
	if err := f.admin.QueryRow(`SELECT sql_started_at, status FROM business_data_query_logs WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&auditSQLStarted, new(string)); err != nil {
		t.Fatal(err)
	}
	if !auditSQLStarted.Valid {
		t.Fatalf("audit sql_started_at must be set from adapter receipt")
	}
	if err := f.admin.QueryRow(`SELECT sql_started_at, phase FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&sqlStarted, &leasePhase); err != nil {
		t.Fatal(err)
	}
	if !sqlStarted.Valid || leasePhase != "terminal" {
		t.Fatalf("lease sql_started=%v phase=%q", sqlStarted.Valid, leasePhase)
	}
}

// TestPG8ExecutorDisabledPolicyDeniesWithoutSQL verifies authoritative policy
// enabled=false denies in admission, finalizes terminal denial with outbox,
// and dispatches zero MySQL SQL.
func TestPG8ExecutorDisabledPolicyDeniesWithoutSQL(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET enabled=false WHERE namespace='business_data'`); err != nil {
		t.Fatal(err)
	}
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111112", "evt-exec-disabled")
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil || CodeOf(err) != CodeBusinessDataDisabled {
		t.Fatalf("disabled policy must deny BUSINESS_DATA_DISABLED, got %v/%v", res, err)
	}
	// Ensure error text carries no driver text.
	if err.Error() == "" || len(err.Error()) > 64 {
		t.Fatalf("error must be fixed code text, got %q", err.Error())
	}
	if sessProv.openCalls != 0 || sessProv.session.querySQL != "" {
		t.Fatalf("disabled policy dispatched SQL: openCalls=%d query=%q", sessProv.openCalls, sessProv.session.querySQL)
	}
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "denied" {
		t.Fatalf("audit status=%q want denied", status)
	}
	var outbox int
	var leaseRows int
	_ = f.admin.QueryRow(`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&outbox)
	_ = f.admin.QueryRow(`SELECT count(*) FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&leaseRows)
	if outbox != 1 || leaseRows != 0 {
		t.Fatalf("denial outbox=%d leases=%d want 1/0", outbox, leaseRows)
	}
}

// TestPG8ExecutorIsolatedPolicyGate verifies isolated entry is denied when
// allow_isolated_access=false and allowed when true.
func TestPG8ExecutorIsolatedPolicyGate(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111113", "evt-exec-iso-denied")
	req.Inv = f.sealInvocationEntry(t, req.Inv.QueryID(), req.Inv.EventKey(), EntryPointIsolated)
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("isolated with allow=false must deny PERMISSION_DENIED, got %v/%v", res, err)
	}
	if sessProv.openCalls != 0 {
		t.Fatalf("isolated denial dispatched SQL")
	}
	// Allow isolated and compiles a second request with a new query id.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_policy SET allow_isolated_access=true WHERE namespace='business_data'`); err != nil {
		t.Fatal(err)
	}
	req2 := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111114", "evt-exec-iso-allowed")
	req2.Inv = f.sealInvocationEntry(t, req2.Inv.QueryID(), req2.Inv.EventKey(), EntryPointIsolated)
	res2, err := exec.Execute(ctx, req2)
	if err != nil || res2 == nil || res2.Status != "succeeded" {
		t.Fatalf("isolated with allow=true must succeed, got %v/%v", res2, err)
	}
	if sessProv.openCalls != 1 {
		t.Fatalf("allowed isolated openCalls=%d want 1", sessProv.openCalls)
	}
}

// TestPG8ExecutorRevokedGrantDenied verifies a revoked grant denies before
// SQL and finalizes a terminal denial.
func TestPG8ExecutorRevokedGrantDenied(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	if _, err := f.admin.ExecContext(ctx, `UPDATE business_data_grants SET revoked_at=clock_timestamp()
WHERE source_id=$1 AND user_id=$2 AND table_id='sample_table'`, f.sourceID, f.userID); err != nil {
		t.Fatal(err)
	}
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111115", "evt-exec-revoked")
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil || CodeOf(err) != CodePermissionDenied {
		t.Fatalf("revoked grant must deny PERMISSION_DENIED, got %v/%v", res, err)
	}
	if sessProv.openCalls != 0 {
		t.Fatalf("revoked grant dispatched SQL")
	}
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "denied" {
		t.Fatalf("audit status=%q want denied", status)
	}
}

// TestPG8ExecutorTypedNilSessionNoPanicQuarantines verifies a typed-nil
// ExecSession from Open never panics on any termination/fence path and
// quarantines retaining quota.
func TestPG8ExecutorTypedNilSessionNoPanicQuarantines(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	sessProv.typedNil = true
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111116", "evt-exec-typednil")
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil {
		t.Fatalf("typed-nil session must fail, got %v/%v", res, err)
	}
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("code=%q want SOURCE_UNAVAILABLE", CodeOf(err))
	}
	var phase string
	var terminal sql.NullTime
	if err := f.admin.QueryRow(`SELECT phase, terminal_at FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&phase, &terminal); err != nil {
		t.Fatal(err)
	}
	if phase != "quarantined" || terminal.Valid {
		t.Fatalf("typed-nil session lease must be quarantined active, got phase=%q terminal=%v", phase, terminal.Valid)
	}
}

// TestPG8ExecutorTrustedNotDispatchedOpenError verifies a structured
// not-dispatched Open failure terminalizes without termination evidence and
// keeps no lease.
func TestPG8ExecutorTrustedNotDispatchedOpenError(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	sessProv.openErr = &SessionOpenError{Phase: "provider", Dispatched: false, Code: CodeSourceUnavailable}
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111117", "evt-exec-notdispatched")
	res, err := exec.Execute(ctx, req)
	if res != nil || CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("not-dispatched open failure must return SOURCE_UNAVAILABLE, got %v/%v", res, err)
	}
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "source_error" {
		t.Fatalf("audit status=%q want source_error", status)
	}
	var phase string
	var terminal sql.NullTime
	if err := f.admin.QueryRow(`SELECT phase, terminal_at FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&phase, &terminal); err != nil {
		t.Fatal(err)
	}
	if phase != "terminal" || !terminal.Valid {
		t.Fatalf("not-dispatched lease must terminalize, got phase=%q terminal=%v", phase, terminal.Valid)
	}
}

// TestPG8ExecutorUnknownOpenQuarantines verifies an untyped/unknown Open
// failure quarantines conservatively and retains quota (no fabricated bytes).
func TestPG8ExecutorUnknownOpenQuarantines(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	sessProv.openErr = os.ErrDeadlineExceeded
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111118", "evt-exec-unknown")
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil {
		t.Fatalf("unknown open failure must fail, got %v/%v", res, err)
	}
	var phase string
	var terminal sql.NullTime
	if err := f.admin.QueryRow(`SELECT phase, terminal_at FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&phase, &terminal); err != nil {
		t.Fatal(err)
	}
	if phase != "quarantined" || terminal.Valid {
		t.Fatalf("unknown open failure lease must stay quarantined active: phase=%q terminal=%v",
			phase, terminal.Valid)
	}
}

// TestPG8ExecutorQueryErrorObserverPaths verifies unknown-dispatch
// termination: active thread quarantines; exact inactive evidence confirms
// and finalizes terminal source_error without a forged sql_started_at.
func TestPG8ExecutorQueryErrorObserverPaths(t *testing.T) {
	for _, tc := range []struct {
		name       string
		active     bool
		wantPhase  string
		wantStatus string
	}{
		{"active quarantines", true, "quarantined", "source_error"},
		{"inactive exact confirms", false, "terminal", "source_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, exec, sessProv, obs := newPGExecutorFixture(t)
			ctx := context.Background()
			sessProv.session.queryErr = &mysqlDriverErrorForTest{}
			obs.active = tc.active
			req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111119", "evt-exec-queryerr-"+tc.name)
			res, err := exec.Execute(ctx, req)
			if res != nil || CodeOf(err) != CodeSourceUnavailable {
				t.Fatalf("expected SOURCE_UNAVAILABLE, got %v/%v", res, err)
			}
			var phase string
			var terminal sql.NullTime
			var sqlStarted sql.NullTime
			if err := f.admin.QueryRow(`SELECT phase, terminal_at,
		sql_started_at FROM business_data_query_leases WHERE query_id=$1`, req.Inv.QueryID()).Scan(&phase, &terminal,
				&sqlStarted); err != nil {
				t.Fatal(err)
			}
			if phase != tc.wantPhase {
				t.Fatalf("phase=%q want %q (terminal=%v)", phase, tc.wantPhase, terminal.Valid)
			}
			if sqlStarted.Valid {
				t.Fatalf("sql_started_at must stay NULL without adapter receipt")
			}
			if obs.calls == 0 {
				t.Fatalf("observer was not consulted")
			}
		})
	}
}

// TestPG8ExecutorReceiptRequirement: a session that returns rows but does not
// implement/emit the adapter receipt must not have sql_started_at recorded;
// the executor fails closed after the simulated send (quarantine/terminal by
// evidence) and never releases bytes.
func TestPG8ExecutorReceiptRequirement(t *testing.T) {
	f, exec, sessProv, obs := newPGExecutorFixture(t)
	ctx := context.Background()
	// Fake session emits no receipt (not a valid SQL proof).
	sessProv.session.emitReceipt = false
	obs.active = true
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111120", "evt-exec-noreceipt")
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil {
		t.Fatalf("missing receipt must fail closed, got %v/%v", res, err)
	}
	if CodeOf(err) != CodeOutputEncodingError {
		t.Fatalf("code=%q want OUTPUT_ENCODING_ERROR", CodeOf(err))
	}
	var phase string
	var sqlStarted sql.NullTime
	if err := f.admin.QueryRow(`SELECT phase, sql_started_at FROM business_data_query_leases WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&phase, &sqlStarted); err != nil {
		t.Fatal(err)
	}
	if phase != "quarantined" || sqlStarted.Valid {
		t.Fatalf("no-receipt lease phase=%q sql_started=%v want quarantined/NULL", phase, sqlStarted.Valid)
	}
}

// TestPG8ExecutorCommitUncertainDiscardsBytes verifies an unknown COMMIT
// outcome returns a fixed CoordinatorUnavailable with no bytes even though the
// atomic state may have committed.
func TestPG8ExecutorCommitUncertainDiscardsBytes(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	// Arm the lost-ack fault only after admission, query, receipt recording
	// and lease updates, immediately before the terminal Finalize transaction:
	// ScanRows' first Next happens after RecordBusinessSQLStarted returned.
	sessProv.session.rows = &pgTestRowSource{
		rows: []Row{{int64(1)}},
		onNext: func() {
			f.pools.testAfterCommitBeforeAck = func() error { return os.ErrDeadlineExceeded }
		},
	}
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111121", "evt-exec-uncertain")
	res, err := exec.Execute(ctx, req)
	f.pools.testAfterCommitBeforeAck = nil
	if res != nil || err == nil {
		t.Fatalf("commit uncertainty must return no bytes, got %v/%v", res, err)
	}
	if CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("code=%q want COORDINATOR_UNAVAILABLE", CodeOf(err))
	}
	// Atomic state committed exactly once.
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "succeeded" {
		t.Fatalf("committed audit status=%q want succeeded", status)
	}
	var outbox int
	_ = f.admin.QueryRow(`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`,
		req.Inv.QueryID()).Scan(&outbox)
	if outbox != 1 {
		t.Fatalf("committed outbox=%d want 1", outbox)
	}
}

// TestPG8ExecutorFinalizePolicyFlip: policy becomes disabled after admission
// but before Finalize; the single Finalize transaction converts the would-be
// success into a fixed policy denial with no bytes.
func TestPG8ExecutorFinalizePolicyFlip(t *testing.T) {
	f, exec, sessProv, _ := newPGExecutorFixture(t)
	ctx := context.Background()
	req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111122", "evt-exec-flip")
	sessProv.session.onQuery = func() {
		_, _ = f.admin.ExecContext(context.Background(),
			`UPDATE business_data_policy SET enabled=false WHERE namespace='business_data'`)
	}
	res, err := exec.Execute(ctx, req)
	if res != nil || err == nil || CodeOf(err) != CodeBusinessDataDisabled {
		t.Fatalf("finalize policy flip must deny BUSINESS_DATA_DISABLED, got %v/%v", res, err)
	}
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "denied" {
		t.Fatalf("audit status=%q want denied", status)
	}
}

// TestPG8ExecutorAdmissionLimitsThroughExecute verifies rate and concurrency
// limits reached via PGExecutor.Execute return terminal limit statuses and
// zero SQL.
func TestPG8ExecutorAdmissionLimitsThroughExecute(t *testing.T) {
	t.Run("concurrency limited", func(t *testing.T) {
		f, exec, sessProv, _ := newPGExecutorFixture(t)
		ctx := context.Background()
		// Hold an active lease for the fixture user.
		invHold := f.sealInvocation(t, "aaaaaaaa-1111-1111-1111-111111111123", "evt-hold")
		attempt, err := f.control.BeginAttempt(ctx, invHold)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput()); err != nil {
			t.Fatal(err)
		}
		req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111124", "evt-exec-concurrency")
		res, err := exec.Execute(ctx, req)
		if res != nil || CodeOf(err) != CodeConcurrencyLimited {
			t.Fatalf("expected CONCURRENCY_LIMITED, got %v/%v", res, err)
		}
		if sessProv.openCalls != 0 {
			t.Fatalf("concurrency limit dispatched SQL")
		}
		if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "concurrency_limited" {
			t.Fatalf("audit status=%q want concurrency_limited", status)
		}
	})
	t.Run("rate limited", func(t *testing.T) {
		f, exec, sessProv, _ := newPGExecutorFixture(t)
		ctx := context.Background()
		// Seed three recent consumed query_starts in the rolling window
		// (cannot use the active lease; starts alone reach global QPS 3).
		for i, id := range []string{
			"bbbbbbbb-1111-1111-1111-111111111111",
			"bbbbbbbb-1111-1111-1111-111111111112",
			"bbbbbbbb-1111-1111-1111-111111111113",
		} {
			_ = i
			if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_query_starts (query_id, namespace, admitted_at)
VALUES ($1, 'business_data', clock_timestamp())`, id); err != nil {
				t.Fatal(err)
			}
		}
		req := pgExecRequest(t, f, "aaaaaaaa-1111-1111-1111-111111111125", "evt-exec-rate")
		res, err := exec.Execute(ctx, req)
		if res != nil || CodeOf(err) != CodeRateLimited {
			t.Fatalf("expected RATE_LIMITED, got %v/%v", res, err)
		}
		if sessProv.openCalls != 0 {
			t.Fatalf("rate limit dispatched SQL")
		}
		if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "rate_limited" {
			t.Fatalf("audit status=%q want rate_limited", status)
		}
	})
}

// avoiding an import cycle in the test helper: tiny error type that is not a
// fixed businessdata Error, so classifyRuntimeError maps it to SOURCE_UNAVAILABLE.
type mysqlDriverErrorForTest struct{}

func (*mysqlDriverErrorForTest) Error() string { return "synthetic driver failure" }

// verify no unused imports or helper collisions.
var (
	_ = sql.ErrNoRows
	_ = sha256.Sum256
	_ = json.Marshal
	_ = filepath.Join
)
