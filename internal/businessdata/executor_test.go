package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// fake ports for executor tests; all synthetic, no DB/network.

type fakeTicket struct {
	id        string
	activeErr error
	completed []string
	mu        sync.Mutex
}

func (t *fakeTicket) QueryID() string { return t.id }
func (t *fakeTicket) Active(context.Context) error {
	return t.activeErr
}

func (t *fakeTicket) Complete(_ context.Context, status string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.completed = append(t.completed, status)
	return nil
}

type fakeGate struct {
	ticket *fakeTicket
	err    error
	got    AdmissionRequest
	calls  int
}

func (g *fakeGate) Admit(_ context.Context, req AdmissionRequest) (AdmissionTicket, error) {
	g.calls++
	g.got = req
	if g.err != nil {
		return nil, g.err
	}
	if g.ticket == nil {
		g.ticket = &fakeTicket{id: req.QueryID}
	}
	return g.ticket, nil
}

type fakeVerifier struct {
	err   error
	calls int
	last  VerificationRequest
}

func (v *fakeVerifier) VerifyBeforeReturn(_ context.Context, req VerificationRequest) error {
	v.calls++
	v.last = req
	return v.err
}

type fakeLease struct {
	terminating []string
	confirmed   []TerminationEvidence
	quarantined []string
}

func (l *fakeLease) MarkTerminating(_ context.Context, queryID string) error {
	l.terminating = append(l.terminating, queryID)
	return nil
}

func (l *fakeLease) ConfirmTerminated(_ context.Context, _ string, ev TerminationEvidence) error {
	l.confirmed = append(l.confirmed, ev)
	return nil
}

func (l *fakeLease) Quarantine(_ context.Context, queryID string, reason string) error {
	l.quarantined = append(l.quarantined, queryID+":"+reason)
	return nil
}

type fakeObserver struct {
	active      bool
	err         error
	calls       int
	lastConnID  int64
	lastGen     int64
	failObserve bool
}

func (o *fakeObserver) Observe(_ context.Context, _ SourceEndpoint, id ThreadIdentity) (bool, error) {
	o.calls++
	o.lastConnID = id.ConnectionID
	o.lastGen = id.SourceGeneration
	if o.failObserve {
		return true, errors.New("observer unavailable")
	}
	return o.active, o.err
}

type fakeRowSource struct {
	rows   []Row
	idx    int
	err    error
	closed bool
	onNext func(n int)
}

func (s *fakeRowSource) Next() bool {
	if s.onNext != nil {
		s.onNext(s.idx)
	}
	if s.idx >= len(s.rows) {
		return false
	}
	s.idx++
	return true
}
func (s *fakeRowSource) Row() Row     { return s.rows[s.idx-1] }
func (s *fakeRowSource) Err() error   { return s.err }
func (s *fakeRowSource) Close() error { s.closed = true; return nil }

type fakeSession struct {
	connID         int64
	plan           []byte
	explainErr     error
	armErr         error
	queryErr       error
	rows           *fakeRowSource
	closeErr       error
	explainCalls   int
	armCalls       int
	armMS          []int
	querySQL       string
	queryArgs      []any
	closed         bool
	order          *[]string
	onQuery        func()
	explainSQLSeen string
	explainArgSeen []any
}

func (s *fakeSession) addOrder(ev string) {
	if s.order != nil {
		*s.order = append(*s.order, ev)
	}
}

func (s *fakeSession) Explain(_ context.Context, sql string, args []any) ([]byte, error) {
	s.explainCalls++
	s.explainSQLSeen = sql
	s.explainArgSeen = append([]any(nil), args...)
	s.addOrder("explain")
	if s.explainErr != nil {
		return nil, s.explainErr
	}
	return s.plan, nil
}

func (s *fakeSession) ArmTimeout(_ context.Context, ms int) error {
	s.armCalls++
	s.armMS = append(s.armMS, ms)
	if s.armErr != nil {
		return s.armErr
	}
	return nil
}

func (s *fakeSession) Query(_ context.Context, sql string, args []any) (RowSource, error) {
	s.querySQL = sql
	s.queryArgs = append([]any(nil), args...)
	s.addOrder("query")
	if s.onQuery != nil {
		s.onQuery()
	}
	if s.queryErr != nil {
		return nil, s.queryErr
	}
	return s.rows, nil
}
func (s *fakeSession) ConnectionID() int64 { return s.connID }
func (s *fakeSession) Close() error {
	s.closed = true
	s.addOrder("close")
	return s.closeErr
}

type fakeSessions struct {
	session *fakeSession
	err     error
	calls   int
	lastEP  SourceEndpoint
	lastMS  int
}

func (p *fakeSessions) Open(_ context.Context, ep SourceEndpoint, _ SecretMaterial, ms int) (ExecSession, error) {
	p.calls++
	p.lastEP = ep
	p.lastMS = ms
	if p.err != nil {
		return nil, p.err
	}
	return p.session, nil
}
func (p *fakeSessions) Close() error { return nil }

func executorTestPlan(tables int, rows int) []byte {
	var blocks []string
	for i := 0; i < tables; i++ {
		name := string(rune('0' + i))
		blocks = append(blocks, `{"table_name":"t`+name+`","rows_examined_per_scan":`+
			itoa(rows)+`,"select_type":"SIMPLE"}`)
	}
	return []byte(`{"query_block":{"select_id":1,"cost_info":{"query_cost":"1.0"},"nested_loop":[` +
		strings.Join(blocks, ",") + `]}}`)
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func planJSON(tables, rows int, extra string) string {
	var blocks []string
	for i := 0; i < tables; i++ {
		blocks = append(blocks, `{"table_name":"t`+string(rune('0'+i))+`","rows_examined_per_scan":`+
			itoa(rows)+`,"select_type":"SIMPLE"}`)
	}
	return `{"query_block":{"select_id":1,` + extra + `"nested_loop":[` + strings.Join(blocks, ",") + `]}}`
}

func planOrderJSON(filesort, _ bool) string {
	if filesort {
		return `{"query_block":{"ordering_operation":{"using_filesort":true,` +
			`"table":{"table_name":"t","rows_examined_per_scan":10}}}}`
	}
	return `{"query_block":{"grouping_operation":{"using_temporary_table":true,` +
		`"table":{"table_name":"t","rows_examined_per_scan":10}}}}`
}

func newTestExecutor() (
	*Executor,
	*fakeGate,
	*fakeVerifier,
	*fakeSessions,
	*fakeSession,
	*fakeObserver,
	*fakeLease,
	NowFunc,
) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	gate := &fakeGate{}
	verifier := &fakeVerifier{}
	rows := &fakeRowSource{rows: []Row{{int64(1)}}}
	sess := &fakeSession{connID: 77, plan: executorTestPlan(1, 10), rows: rows}
	sessions := &fakeSessions{session: sess}
	obs := &fakeObserver{active: false}
	lease := &fakeLease{}
	exec := &Executor{
		Admission:         gate,
		PreReturnVerifier: verifier,
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			"source-synthetic-1": {
				SourceID: "source-synthetic-1", Generation: 3,
				Network: "tcp", Address: "127.0.0.1:3306", Database: "synthetic_db",
			},
		}},
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: "readonly_synthetic", Password: "synthetic-password", Generation: 3},
		}},
		Sessions:    sessions,
		Termination: obs,
		Leases:      lease,
		Now:         clock,
	}
	return exec, gate, verifier, sessions, sess, obs, lease, clock
}

func executorTestRequest(t *testing.T) ExecuteRequest {
	t.Helper()
	q, err := json.Marshal(sampleQuery(nil))
	if err != nil {
		t.Fatal(err)
	}
	return ExecuteRequest{
		QueryID:   "11111111-2222-3333-4444-555555555555",
		RequestID: RequestID{Int: 7},
		RawQuery:  q,
		Catalog:   syntheticCatalog(),
		Grant:     syntheticGrant(),
	}
}

func TestExecutorNilPortsFailClosed(t *testing.T) {
	base := func() *Executor {
		exec, _, _, _, _, _, _, _ := newTestExecutor()
		return exec
	}
	cases := []struct {
		name string
		mut  func(*Executor)
		code Code
	}{
		{"nil admission", func(x *Executor) { x.Admission = nil }, CodeAuditUnavailable},
		{"nil verifier", func(x *Executor) { x.PreReturnVerifier = nil }, CodePermissionDenied},
		{"nil sources", func(x *Executor) { x.Sources = nil }, CodeSourceUnavailable},
		{"nil secrets", func(x *Executor) { x.Secrets = nil }, CodeSourceUnavailable},
		{"nil sessions", func(x *Executor) { x.Sessions = nil }, CodeSourceUnavailable},
	}
	for _, tc := range cases {
		exec := base()
		tc.mut(exec)
		got, err := exec.Execute(context.Background(), executorTestRequest(t))
		if err == nil || got != nil || CodeOf(err) != tc.code {
			t.Errorf("%s: expected %s with no result, got %v/%v", tc.name, tc.code, got, err)
		}
	}
	// Admission gate error => zero MySQL SQL.
	exec, gate, _, sessions, sess, _, _, _ := newTestExecutor()
	gate.err = errors.New("pg down: secret dsn")
	_, err := exec.Execute(context.Background(), executorTestRequest(t))
	if CodeOf(err) != CodeAuditUnavailable {
		t.Fatalf("admission failure must be AUDIT_UNAVAILABLE, got %v", err)
	}
	if sessions.calls != 0 || sess.explainCalls != 0 {
		t.Fatalf("admission failure must not open MySQL")
	}
	if err.Error() != "AUDIT_UNAVAILABLE" {
		t.Fatalf("foreign error leaked: %q", err.Error())
	}
}

func TestExecutorSuccessPathAndOrder(t *testing.T) {
	exec, gate, verifier, sessions, sess, _, lease, _ := newTestExecutor()
	var order []string
	sess.order = &order
	req := executorTestRequest(t)
	res, err := exec.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("success path failed: %v", err)
	}
	if res.Status != "succeeded" || res.QueryID != req.QueryID {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(res.RPCBytes) > MaxRPCBytes {
		t.Fatalf("RPC over budget: %d", len(res.RPCBytes))
	}
	env, payload := decodeEnvelope(t, res.RPCBytes)
	if string(env.ID) != "7" {
		t.Fatalf("request id mismatch: %s", env.ID)
	}
	if payload["status"] != "succeeded" || payload["row_count"].(json.Number).String() != "1" {
		t.Fatalf("unexpected payload: %v", payload)
	}
	if payload["result_bytes"].(json.Number).String() != itoa(len(res.RPCBytes)) {
		t.Fatalf("result_bytes mismatch")
	}
	if gate.got.QueryID != req.QueryID || gate.got.UserID != "user-synthetic-1" ||
		gate.got.SourceID != "source-synthetic-1" {
		t.Fatalf("admission request mismatch: %+v", gate.got)
	}
	if sessions.calls != 1 || sessions.lastMS != 5000 || !sess.closed {
		t.Fatalf("session lifecycle mismatch: calls=%d ms=%d closed=%v", sessions.calls, sessions.lastMS, sess.closed)
	}
	if verifier.calls != 2 {
		t.Fatalf("expected pre-return verify twice, got %d", verifier.calls)
	}
	if verifier.last.Snapshot.UserID != "user-synthetic-1" || verifier.last.Snapshot.SourceID != "source-synthetic-1" {
		t.Fatalf("verifier snapshot missing identity: %+v", verifier.last.Snapshot)
	}
	if strings.Contains(sess.querySQL, "alpha") || !strings.HasPrefix(sess.querySQL, "SELECT ") {
		t.Fatalf("query SQL invalid or leaked value: %s", sess.querySQL)
	}
	if len(sess.queryArgs) != 2 || sess.queryArgs[0] != 101 || sess.queryArgs[1] != 0 {
		t.Fatalf("expected read-ahead limit+1 bind args [101,0], got %#v", sess.queryArgs)
	}
	if len(sess.explainArgSeen) != 2 {
		t.Fatalf("explain did not bind args: %#v", sess.explainArgSeen)
	}
	if !strings.HasPrefix(sess.explainSQLSeen, "EXPLAIN FORMAT=JSON SELECT ") {
		t.Fatalf("explain template invalid: %s", sess.explainSQLSeen)
	}
	if strings.Contains(strings.ToUpper(sess.explainSQLSeen), "ANALYZE") {
		t.Fatalf("EXPLAIN must not be ANALYZE")
	}
	if len(gate.ticket.completed) != 1 || gate.ticket.completed[0] != "succeeded" {
		t.Fatalf("ticket completion mismatch: %v", gate.ticket.completed)
	}
	if len(lease.quarantined) != 0 || len(lease.confirmed) != 0 {
		t.Fatalf("unexpected lease activity on success")
	}
	// Session closes before verification/encoding; verify order has close
	// before final verifier call cannot be observed via order slice, but
	// ensure close happened.
}

func TestExecutorPreReturnRevocationDiscardsBuffer(t *testing.T) {
	exec, gate, verifier, _, sess, _, _, _ := newTestExecutor()
	verifier.err = NewError(CodeRevokedBeforeReturn)
	req := executorTestRequest(t)
	res, err := exec.Execute(context.Background(), req)
	if err == nil || res != nil {
		t.Fatalf("revoked before return must discard bytes, got %+v", res)
	}
	if CodeOf(err) != CodeRevokedBeforeReturn {
		t.Fatalf("expected REVOKED_BEFORE_RETURN, got %v", err)
	}
	if !sess.closed {
		t.Fatalf("session must be closed even on revocation")
	}
	if got := gate.ticket.completed; len(got) == 0 {
		t.Fatalf("terminal status not recorded")
	} else if got[len(got)-1] != TerminalDenied {
		t.Fatalf("revocation terminal status = %v", got)
	}
}

func TestExecutorRemaining199MSMeansZeroSQL(t *testing.T) {
	exec, gate, _, sessions, sess, _, _, _ := newTestExecutor()
	// The clock advances to 199ms before budget (4801ms elapsed of 5s) right
	// at the server-timeout computation by using a gate that advances time.
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	exec.Now = func() time.Time { return now }
	gate.ticket = &fakeTicket{id: "11111111-2222-3333-4444-555555555555"}
	// Wrap Admission to advance the shared clock by 4801ms.
	exec.Admission = &advancingGate{ticket: gate.ticket, advance: 4801 * time.Millisecond, now: &now}
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if err == nil || res != nil || CodeOf(err) != CodeTimedOut {
		t.Fatalf("199ms remaining must be TIMED_OUT with no SQL, got %v/%v", res, err)
	}
	if sessions.calls != 0 || sess.explainCalls != 0 {
		t.Fatalf("remaining 199ms dispatched SQL: open=%d explain=%d", sessions.calls, sess.explainCalls)
	}
	if got := gate.ticket.completed; len(got) != 1 || got[0] != TerminalTimedOut {
		t.Fatalf("expected timed_out terminal status, got %v", got)
	}
}

type advancingGate struct {
	ticket  *fakeTicket
	advance time.Duration
	now     *time.Time
}

func (g *advancingGate) Admit(context.Context, AdmissionRequest) (AdmissionTicket, error) {
	*g.now = g.now.Add(g.advance)
	return g.ticket, nil
}

func TestExecutorCancelDuringScanQuarantinesWhenNotVerified(t *testing.T) {
	exec, _, _, _, sess, obs, lease, _ := newTestExecutor()
	ctx, cancel := context.WithCancel(context.Background())
	sess.rows = &fakeRowSource{
		rows: []Row{{int64(1)}, {int64(2)}, {int64(3)}},
		onNext: func(n int) {
			if n == 2 {
				cancel()
			}
		},
	}
	sess.plan = executorTestPlan(1, 10)
	obs.active = true // observer says thread still active -> must quarantine
	res, err := exec.Execute(ctx, executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeCanceled {
		t.Fatalf("cancel during scan must discard and return CANCELED, got %v/%v", res, err)
	}
	if !sess.closed {
		t.Fatalf("session must close on cancel")
	}
	if obs.calls != 1 || obs.lastConnID != 77 || obs.lastGen != 3 {
		t.Fatalf("observer not consulted with thread identity: calls=%d id=%d gen=%d",
			obs.calls, obs.lastConnID, obs.lastGen)
	}
	if len(lease.terminating) != 1 || len(lease.quarantined) != 1 || len(lease.confirmed) != 0 {
		t.Fatalf("expected terminating+quarantine, got %+v", lease)
	}
}

func TestExecutorCancelWithVerifiedInactiveConfirms(t *testing.T) {
	exec, _, _, _, sess, obs, lease, _ := newTestExecutor()
	ctx, cancel := context.WithCancel(context.Background())
	sess.rows = &fakeRowSource{
		rows: []Row{{int64(1)}, {int64(2)}},
		onNext: func(n int) {
			if n == 1 {
				cancel()
			}
		},
	}
	obs.active = false
	res, scanErr := exec.Execute(ctx, executorTestRequest(t))
	if res != nil || CodeOf(scanErr) != CodeCanceled {
		t.Fatalf("expected CANCELED/nil, got %v/%v", res, scanErr)
	}
	if len(lease.confirmed) != 1 || !lease.confirmed[0].ObservedInactive || lease.confirmed[0].ConnectionID != 77 {
		t.Fatalf("expected confirmed termination, got %+v", lease)
	}
	if len(lease.quarantined) != 0 {
		t.Fatalf("verified inactive must not quarantine: %+v", lease.quarantined)
	}
}

func TestExecutorDriverTimeoutMapsAndObserves(t *testing.T) {
	exec, _, _, _, sess, obs, lease, _ := newTestExecutor()
	sess.queryErr = &mysql.MySQLError{Number: 3024, Message: "Maximum execution time exceeded"}
	obs.active = true
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeTimedOut {
		t.Fatalf("driver timeout must map to TIMED_OUT, got %v/%v", res, err)
	}
	if obs.calls != 1 || len(lease.terminating) != 1 || len(lease.quarantined) != 1 {
		t.Fatalf("timeout must mark terminating and quarantine unless verified: %+v obs=%d", lease, obs.calls)
	}
	if strings.Contains(err.Error(), "Maximum") || strings.Contains(err.Error(), "3024") {
		t.Fatalf("driver text leaked: %q", err.Error())
	}
}

func TestExecutorExplainPlanGates(t *testing.T) {
	cases := []struct {
		name string
		plan string
		ok   bool
		tbls int
		aggs bool
	}{
		{"good", planJSON(1, 100, ""), true, 1, false},
		{"row limit", planJSON(1, 50001, ""), false, 1, false},
		{"aggregate row limit", planJSON(1, 20001, ""), false, 1, true},
		{"filesort", planOrderJSON(true, false), false, 1, false},
		{"temporary", planOrderJSON(false, true), false, 1, false},
		{"dependent subquery", `{"query_block":{"table":{"table_name":"t",` +
			`"rows_examined_per_scan":10,"select_type":"DEPENDENT SUBQUERY"}}}`, false, 1, false},
		{"union", `{"query_block":{"table":{"table_name":"t",` +
			`"rows_examined_per_scan":10,"select_type":"UNION"}}}`, false, 1, false},
		{"join buffer", `{"query_block":{"table":{"table_name":"t",` +
			`"rows_examined_per_scan":10},"using_join_buffer":"Block Nested Loop"}}`, false, 1, false},
		{"missing estimate", `{"query_block":{"table":{"table_name":"t","select_type":"SIMPLE"}}}`, false, 1, false},
		{"too many tables", `{"query_block":{"a":{"table_name":"t","rows_examined_per_scan":1},` +
			`"b":{"table_name":"u","rows_examined_per_scan":1}}}`, false, 1, false},
		{"empty", ``, false, 1, false},
		{"garbage", `not json`, false, 1, false},
		{"analyze plan marker", `{"query_block":{"table":{"table_name":"t",` +
			`"rows_examined_per_scan":1},"attached_subqueries":[]}}`, false, 1, false},
	}
	for _, tc := range cases {
		_, err := ValidateExplainPlan([]byte(tc.plan), tc.tbls, tc.aggs)
		if tc.ok && err != nil {
			t.Errorf("%s: expected accept, got %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: expected reject", tc.name)
		}
	}
	// Executor must never reach business SELECT when plan exceeds budget.
	exec, _, _, _, sess, _, _, _ := newTestExecutor()
	sess.plan = []byte(`{"query_block":{"table":{"table_name":"t",` +
		`"rows_examined_per_scan":99999,"select_type":"SIMPLE"}}}`)
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeQueryBudgetExceeded {
		t.Fatalf("over-budget plan must be rejected, got %v/%v", res, err)
	}
	if sess.querySQL != "" {
		t.Fatalf("business SELECT sent after over-budget plan: %s", sess.querySQL)
	}
}

func TestExecutorBadASTAndUnverifiedRelationsRejectedBeforeSQL(t *testing.T) {
	exec, gate, _, sessions, _, _, _, _ := newTestExecutor()
	req := executorTestRequest(t)
	req.RawQuery = []byte(`{"schema_version":1,"table_id":"sample_table",` +
		`"select":[{"field":"id"}],"where":{"field":"notes","op":"eq","value":"x"}}`)
	res, err := exec.Execute(context.Background(), req)
	if res != nil || err == nil {
		t.Fatalf("text filter must be rejected")
	}
	if err == nil || CodeOf(err) != CodeQueryBudgetExceeded {
		t.Fatalf("expected QUERY_BUDGET_EXCEEDED, got %v", err)
	}
	if sessions.calls != 0 {
		t.Fatalf("invalid query must not open MySQL")
	}
	if got := gate.ticket.completed; len(got) != 1 {
		t.Fatalf("denied attempt must complete audit ticket once: %v", got)
	}
}

func TestExecutorActiveRevocationBeforeQueryBlocksSQL(t *testing.T) {
	exec, gate, _, sessions, sess, _, _, _ := newTestExecutor()
	sess.plan = executorTestPlan(1, 10)
	gate.ticket = &fakeTicket{id: "11111111-2222-3333-4444-555555555555", activeErr: NewError(CodeRevokedBeforeReturn)}
	// Ticket validity is now checked before the first SQL/Open, so an inactive
	// ticket must dispatch zero MySQL calls.
	res, err := exec.Execute(context.Background(), executorTestRequest(t))
	if res != nil || CodeOf(err) != CodeRevokedBeforeReturn {
		t.Fatalf("revocation before query must deny, got %v/%v", res, err)
	}
	if sessions.calls != 0 || sess.querySQL != "" {
		t.Fatalf("SQL/Open sent after revocation: opens=%d query=%q", sessions.calls, sess.querySQL)
	}
	if got := gate.ticket.completed; len(got) == 0 || got[len(got)-1] != TerminalDenied {
		t.Fatalf("revocation terminal status = %v", got)
	}
}

func TestSessionEndpointValidationAndTLSBoundary(t *testing.T) {
	valid := SourceEndpoint{SourceID: "s", Generation: 1, Network: "tcp", Address: "127.0.0.1:3306", Database: "d"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid endpoint rejected: %v", err)
	}
	bad := []SourceEndpoint{
		{SourceID: "", Generation: 1, Network: "tcp", Address: "127.0.0.1:3306", Database: "d"},
		{SourceID: "s", Generation: 0, Network: "tcp", Address: "127.0.0.1:3306", Database: "d"},
		{SourceID: "s", Generation: 1, Network: "unix", Address: "127.0.0.1:3306", Database: "d"},
		{SourceID: "s", Generation: 1, Network: "tcp", Address: "host:0", Database: "d"},
		{SourceID: "s", Generation: 1, Network: "tcp", Address: "user@host:3306", Database: "d"},
		{SourceID: "s", Generation: 1, Network: "tcp", Address: "127.0.0.1:3306", Database: "bad;db"},
		{SourceID: "s", Generation: 1, Network: "tcp", Address: "127.0.0.1:3306", Database: "d", TLSMode: "bogus"},
	}
	for i, ep := range bad {
		if err := ep.Validate(); err == nil {
			t.Errorf("endpoint %d accepted: %+v", i, ep)
		}
	}
	// Plaintext allowed only for loopback synthetic endpoints.
	if !validateTLSModeForLoopback(SourceEndpoint{Address: "127.0.0.1:3306"}) {
		t.Fatalf("loopback synthetic endpoint should allow plaintext test config")
	}
	if validateTLSModeForLoopback(SourceEndpoint{Address: "10.0.0.5:3306"}) {
		t.Fatalf("non-loopback plaintext endpoint must be refused")
	}
	if !validateTLSModeForLoopback(SourceEndpoint{Address: "10.0.0.5:3306", TLSMode: "true"}) {
		t.Fatalf("TLS endpoint should be allowed")
	}
}

func TestSecretMaterialRedactsString(t *testing.T) {
	s := SecretMaterial{Username: "u-secret", Password: "p-secret", Generation: 4}
	if strings.Contains(s.String(), "u-secret") || strings.Contains(s.String(), "p-secret") {
		t.Fatalf("secret material String leaked credentials: %s", s.String())
	}
	if strings.Contains(s.GoString(), "p-secret") {
		t.Fatalf("secret material GoString leaked credentials")
	}
}
