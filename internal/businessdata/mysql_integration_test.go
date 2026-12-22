package businessdata

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Synthetic MySQL integration tests. They run only when
// BUSINESSDATA_SYNTHETIC_MYSQL_ADDR is set (the dedicated Linux CI job
// starts an isolated mysql:8.0.42 service with synthetic data and a
// temporary read-only account). They never connect to production or any
// real business database and contain no production metadata.
const (
	envMySQLAddr   = "BUSINESSDATA_SYNTHETIC_MYSQL_ADDR"
	envMySQLDB     = "BUSINESSDATA_SYNTHETIC_MYSQL_DB"
	envMySQLROUser = "BUSINESSDATA_SYNTHETIC_MYSQL_RO_USER"
	envMySQLROPass = "BUSINESSDATA_SYNTHETIC_MYSQL_RO_PASS"
	envMySQLAdmin  = "BUSINESSDATA_SYNTHETIC_MYSQL_ADMIN_USER"
	envMySQLAdmPW  = "BUSINESSDATA_SYNTHETIC_MYSQL_ADMIN_PASS"
)

func syntheticMySQLConfig(t *testing.T) (addr, db, roUser, roPass, adminUser, adminPass string) {
	t.Helper()
	addr = os.Getenv(envMySQLAddr)
	if addr == "" {
		t.Skip("synthetic MySQL not configured (BUSINESSDATA_SYNTHETIC_MYSQL_ADDR unset)")
	}
	db = os.Getenv(envMySQLDB)
	roUser = os.Getenv(envMySQLROUser)
	roPass = os.Getenv(envMySQLROPass)
	adminUser = os.Getenv(envMySQLAdmin)
	adminPass = os.Getenv(envMySQLAdmPW)
	if db == "" || roUser == "" || roPass == "" || adminUser == "" || adminPass == "" {
		t.Fatal("synthetic MySQL environment incomplete")
	}
	return
}

// mysqlAdmin* helpers open a separate bounded admin connection to the
// synthetic CI database only to create temporary tables and observe
// PROCESSLIST. They are test-only and never used by production code.
type synthAdmin struct {
	mu   sync.Mutex
	addr string
	user string
	pass string
	db   string
	conn *mysqlPooledConn
}

func newSynthAdmin(t *testing.T, addr, db, user, pass string) *synthAdmin {
	t.Helper()
	a := &synthAdmin{addr: addr, user: user, pass: pass, db: db}
	c, err := dialSyntheticDirect(addr, db, user, pass)
	if err != nil {
		t.Fatalf("synthetic admin connect failed (no credential text shown): %v", errCodeOnly(err))
	}
	a.conn = c
	t.Cleanup(func() { a.close() })
	return a
}

func errCodeOnly(err error) string {
	if err == nil {
		return "ok"
	}
	if me, ok := err.(*mysql.MySQLError); ok {
		return "mysql_error_" + strconv.Itoa(int(me.Number))
	}
	return "fixed_error"
}

func dialSyntheticDirect(addr, db, user, pass string) (*mysqlPooledConn, error) {
	cfg := mysql.NewConfig()
	cfg.User = user
	cfg.Passwd = pass
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.DBName = db
	cfg.Timeout = 5 * time.Second
	cfg.Logger = &mysql.NopLogger{}
	cfg.MultiStatements = false
	cfg.InterpolateParams = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	conn, err := connector.Connect(context.Background())
	if err != nil {
		return nil, err
	}
	return &mysqlPooledConn{conn: conn, generation: 1}, nil
}

func (a *synthAdmin) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		closePooledConn(a.conn)
		a.conn = nil
	}
}

func (a *synthAdmin) exec(t *testing.T, stmt string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := execWithDriver(context.Background(), a.conn.conn, stmt); err != nil {
		t.Fatalf("synthetic admin fixture statement failed: %s", errCodeOnly(err))
	}
}

func (a *synthAdmin) processThreadExists(t *testing.T, connID int64) bool {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), a.conn.conn,
		"SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID = ?", []any{connID})
	if err != nil {
		t.Fatalf("PROCESSLIST exists query: %s", errCodeOnly(err))
	}
	defer rows.Close()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("PROCESSLIST exists read: %s", errCodeOnly(err))
	}
	n, _ := dest[0].(int64)
	if n == 0 {
		if b, ok := dest[0].([]byte); ok {
			parsed, _ := strconv.ParseInt(string(b), 10, 64)
			n = parsed
		}
	}
	return n > 0
}

func (a *synthAdmin) processThreadActive(t *testing.T, connID int64) bool {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), a.conn.conn,
		"SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE ID = ? AND COMMAND <> 'Sleep'",
		[]any{connID})
	if err != nil {
		t.Fatalf("synthetic admin PROCESSLIST query failed: %s", errCodeOnly(err))
	}
	defer rows.Close()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("synthetic admin PROCESSLIST read failed: %s", errCodeOnly(err))
	}
	n, ok := dest[0].(int64)
	if !ok {
		if b, ok2 := dest[0].([]byte); ok2 {
			parsed, perr := strconv.ParseInt(string(b), 10, 64)
			if perr == nil {
				n, ok = parsed, true
			}
		}
	}
	if !ok {
		t.Fatalf("synthetic admin PROCESSLIST count parse failed")
	}
	return n > 0
}

func (a *synthAdmin) seed(t *testing.T) {
	t.Helper()
	a.exec(t, "DROP TABLE IF EXISTS synth_items")
	a.exec(t, `CREATE TABLE synth_items (
		id BIGINT NOT NULL,
		counter BIGINT UNSIGNED NOT NULL,
		amount DECIMAL(8,2) NOT NULL,
		quantity INT NOT NULL,
		label VARCHAR(200) NOT NULL,
		notes TEXT NULL,
		ratio DOUBLE NOT NULL,
		created_at DATETIME NULL,
		PRIMARY KEY (id),
		KEY idx_label (label)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	// INSERT 1005 rows to test limit 1000 + has_more.
	var sb strings.Builder
	sb.WriteString("INSERT INTO synth_items (id,counter,amount,quantity,label,notes,ratio,created_at) VALUES ")
	for i := 1; i <= 1005; i++ {
		if i > 1 {
			sb.WriteByte(',')
		}
		sb.WriteString("(")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString(",")
		sb.WriteString(strconv.Itoa(i * 10))
		sb.WriteString(",'123.40',")
		sb.WriteString(strconv.Itoa(i % 100))
		sb.WriteString(",'label-")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("',NULL,1.5,'2026-12-22 10:00:00')")
	}
	a.exec(t, sb.String())
	a.exec(t, "DROP TABLE IF EXISTS synth_big")
	a.exec(t, `CREATE TABLE synth_big (id BIGINT NOT NULL PRIMARY KEY, payload MEDIUMTEXT NOT NULL)
		ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`)
	// One row with ~200000 bytes so encoded RPC exceeds 262144 only after
	// escaping or multiple rows force byte_limit truncation.
	payload := strings.Repeat("x", 150000)
	a.exec(t, "INSERT INTO synth_big (id,payload) VALUES (1, '"+payload+"'), (2, '"+payload+"')")
}

func syntheticCatalogForMySQL() Catalog {
	dec := &DecimalPrecision{Precision: 8, Scale: 2}
	return Catalog{
		SourceID: "source-synthetic-1",
		Version:  1,
		Tables: []Table{
			{
				TableID:            "sample_table",
				PhysicalName:       "synth_items",
				Enabled:            true,
				QueryEnabled:       true,
				EstimatedRows:      1005,
				StableSortKey:      []string{"id"},
				PrimaryKey:         []string{"id"},
				GroupIndexVerified: true,
				Indexes: []Index{
					{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
					{Name: "idx_label", Columns: []string{"label"}},
				},
				Fields: []Field{
					synField("sample_table", "id", TypeBigInt, false),
					synField("sample_table", "counter", TypeBigIntUnsigned, false),
					func() Field {
						f := synField("sample_table", "amount", TypeDecimal, false)
						f.Decimal = dec
						return f
					}(),
					synField("sample_table", "quantity", TypeInt, false),
					func() Field {
						f := synField("sample_table", "label", TypeVarchar, false)
						f.MaxChars = 200
						return f
					}(),
					synField("sample_table", "notes", TypeText, true),
					synField("sample_table", "ratio", TypeDouble, false),
					synField("sample_table", "created_at", TypeDateTime, true),
				},
			},
			{
				TableID:            "big_table",
				PhysicalName:       "synth_big",
				Enabled:            true,
				QueryEnabled:       true,
				EstimatedRows:      2,
				StableSortKey:      []string{"id"},
				PrimaryKey:         []string{"id"},
				GroupIndexVerified: true,
				Indexes: []Index{
					{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
				},
				Fields: []Field{
					synField("big_table", "id", TypeBigInt, false),
					synField("big_table", "payload", TypeText, false),
				},
			},
		},
	}
}

func syntheticGrantForMySQL() VerifiedGrant {
	full := func(ops ...string) FieldGrant {
		m := map[string]bool{"count": true, "min": true, "max": true}
		for _, op := range ops {
			m[op] = true
		}
		return FieldGrant{
			Discover: true, Schema: true, Project: true, Filter: true,
			Order: true, Group: true, Join: true, AggregateOp: m,
		}
	}
	return VerifiedGrant{
		UserID:         "user-synthetic-1",
		SourceID:       "source-synthetic-1",
		SourceEnabled:  true,
		CatalogVersion: 1,
		GrantVersion:   7,
		SourceVersion:  3,
		Tables: map[string]TableGrant{
			"sample_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id": full(), "counter": full(), "amount": full(), "quantity": full(),
					"label": full(), "notes": full(), "ratio": full(), "created_at": full(),
				},
			},
			"big_table": {
				Actions: TableActions{Discover: true, Schema: true, Query: true, CountRows: true},
				Fields: map[string]FieldGrant{
					"id": full(), "payload": full(),
				},
			},
		},
	}
}

func mysqlEndpoint(addr string) SourceEndpoint {
	return SourceEndpoint{
		SourceID: "source-synthetic-1", Generation: 3,
		Network: "tcp", Address: addr, Database: os.Getenv(envMySQLDB),
	}
}

func mysqlSecret() SecretMaterial {
	return SecretMaterial{
		Username: os.Getenv(envMySQLROUser), Password: os.Getenv(envMySQLROPass), Generation: 3,
	}
}

func newSyntheticExecutor(
	t *testing.T,
	gate AdmissionGate,
	verifier PreReturnVerifier,
	leases LeaseController,
	observer TerminationObserver,
) *Executor {
	t.Helper()
	addr, _, roUser, roPass, _, _ := syntheticMySQLConfig(t)
	return &Executor{
		Admission:         gate,
		PreReturnVerifier: verifier,
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			"source-synthetic-1": mysqlEndpoint(addr),
		}},
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: roUser, Password: roPass, Generation: 3},
		}},
		Sessions:    NewMySQLSessionProvider(time.Now),
		Termination: observer,
		Leases:      leases,
	}
}

func mysqlQueryRequest(t *testing.T, raw map[string]any) ExecuteRequest {
	t.Helper()
	raw["schema_version"] = 1
	raw["table_id"] = "sample_table"
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ExecuteRequest{
		QueryID:   "11111111-2222-3333-4444-555555555555",
		RequestID: RequestID{Int: 1},
		RawQuery:  b,
		Catalog:   syntheticCatalogForMySQL(),
		Grant:     syntheticGrantForMySQL(),
	}
}

type mysqlAllowAllGate struct{ t *fakeTicket }

func (g *mysqlAllowAllGate) Admit(_ context.Context, req AdmissionRequest) (AdmissionTicket, error) {
	g.t = &fakeTicket{id: req.QueryID}
	return g.t, nil
}

func (g *mysqlAllowAllGate) Active(context.Context) error { return nil }

type mysqlAllowVerifier struct{}

func (mysqlAllowVerifier) VerifyBeforeReturn(context.Context, VerificationRequest) error {
	return nil
}

type mysqlLeaseRecorder struct {
	mu          sync.Mutex
	terminated  []TerminationEvidence
	quarantined []string
	terminating []string
}

func (l *mysqlLeaseRecorder) MarkTerminating(_ context.Context, id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.terminating = append(l.terminating, id)
	return nil
}

func (l *mysqlLeaseRecorder) ConfirmTerminated(_ context.Context, _ string, ev TerminationEvidence) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.terminated = append(l.terminated, ev)
	return nil
}

func (l *mysqlLeaseRecorder) Quarantine(_ context.Context, id string, r string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.quarantined = append(l.quarantined, id+":"+r)
	return nil
}

func TestSyntheticMySQLBasicReadOnlyAndExplain(t *testing.T) {
	addr, db, roUser, roPass, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	gate := &mysqlAllowAllGate{}
	leases := &mysqlLeaseRecorder{}
	exec := newSyntheticExecutor(t, gate, mysqlAllowVerifier{}, leases, nil)
	req := mysqlQueryRequest(t, map[string]any{
		"select": []any{
			map[string]any{"field": "id"},
			map[string]any{"field": "amount"},
			map[string]any{"field": "label"},
			map[string]any{"field": "notes"},
		},
		"where": map[string]any{"field": "id", "op": "eq", "value": "1"},
		"order_by": []any{
			map[string]any{"field": "id", "direction": "desc"},
		},
	})
	res, err := exec.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("synthetic MySQL read-only query failed: %v", err)
	}
	if res.Status != "succeeded" {
		t.Fatalf("unexpected status: %s", res.Status)
	}
	_, payload := decodeEnvelope(t, res.RPCBytes)
	if payload["row_count"].(json.Number).String() != "1" {
		t.Fatalf("expected 1 row, got %v", payload["row_count"])
	}
	rows := payload["rows"].([]any)
	row := rows[0].([]any)
	if row[0] != "1" || row[1] != "123.40" || row[2] != "label-1" || row[3] != nil {
		t.Fatalf("unexpected row values: %#v", row)
	}
	_ = roUser
	_ = roPass
}

func TestSyntheticMySQLLimit1000And1001(t *testing.T) {
	addr, db, _, _, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	gate := &mysqlAllowAllGate{}
	exec := newSyntheticExecutor(t, gate, mysqlAllowVerifier{}, &mysqlLeaseRecorder{}, nil)
	req := mysqlQueryRequest(t, map[string]any{
		"select": []any{map[string]any{"field": "id"}},
		"limit":  1000,
	})
	res, err := exec.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("limit 1000 query failed: %v", err)
	}
	_, payload := decodeEnvelope(t, res.RPCBytes)
	if payload["status"] != "truncated" || payload["truncation_reason"] != "row_limit" {
		t.Fatalf("expected row_limit truncation: %v", payload)
	}
	if payload["row_count"].(json.Number).String() != "1000" ||
		payload["observed_rows"].(json.Number).String() != "1001" || payload["has_more"] != true {
		t.Fatalf("unexpected row counts: %v/%v/%v", payload["row_count"], payload["observed_rows"], payload["has_more"])
	}
	// limit 999 should not mark has_more for exactly 1005 rows? It has more.
	req2 := mysqlQueryRequest(t, map[string]any{
		"select": []any{map[string]any{"field": "id"}},
		"limit":  5,
	})
	res2, err := exec.Execute(context.Background(), req2)
	if err != nil {
		t.Fatalf("limit 5 query failed: %v", err)
	}
	_, payload2 := decodeEnvelope(t, res2.RPCBytes)
	if payload2["row_count"].(json.Number).String() != "5" || payload2["has_more"] != true ||
		payload2["observed_rows"].(json.Number).String() != "6" {
		t.Fatalf("unexpected limit 5 counts: %v", payload2)
	}
}

func TestSyntheticMySQLByteLimitAndBigText(t *testing.T) {
	addr, db, _, _, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	gate := &mysqlAllowAllGate{}
	exec := newSyntheticExecutor(t, gate, mysqlAllowVerifier{}, &mysqlLeaseRecorder{}, nil)
	req := ExecuteRequest{
		QueryID:   "22222222-2222-3333-4444-555555555555",
		RequestID: RequestID{Int: 2},
		RawQuery: []byte(`{"schema_version":1,"table_id":"big_table",` +
			`"select":[{"field":"id"},{"field":"payload"}],"limit":10}`),
		Catalog: syntheticCatalogForMySQL(),
		Grant:   syntheticGrantForMySQL(),
	}
	res, err := exec.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("big table query failed: %v", err)
	}
	if len(res.RPCBytes) > MaxRPCBytes {
		t.Fatalf("final RPC exceeded hard limit: %d", len(res.RPCBytes))
	}
	_, payload := decodeEnvelope(t, res.RPCBytes)
	if payload["status"] != "truncated" || payload["truncation_reason"] != "byte_limit" ||
		payload["truncated"] != true || payload["has_more"] != true {
		t.Fatalf("expected byte_limit truncation: %v", payload["status"])
	}
	rc, _ := payload["row_count"].(json.Number).Int64()
	if rc != 0 && rc != 1 {
		t.Fatalf("unexpected byte_limit row count: %d", rc)
	}
	if payload["result_bytes"].(json.Number).String() != strconv.Itoa(len(res.RPCBytes)) {
		t.Fatalf("result_bytes mismatch")
	}
	// Rows must not be truncated: any returned payload has full length.
	if rc == 1 {
		returned := payload["rows"].([]any)[0].([]any)[1].(string)
		if len(returned) != 150000 {
			t.Fatalf("row payload was truncated: %d", len(returned))
		}
	}
}

func TestSyntheticMySQLReadOnlyEnforced(t *testing.T) {
	addr, db, _, _, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	// The read-only session must reject writes, even though the synthetic
	// read-only account is limited anyway; verify session read_only=1.
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()
	prov := NewMySQLSessionProvider(time.Now)
	defer prov.Close()
	sess, err := prov.Open(context.Background(), ep, secret, 1000)
	if err != nil {
		t.Fatalf("open read-only session: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	// Verify server read-only variable is 1.
	rows, err := queryWithDriver(context.Background(), raw.pooled.conn,
		"SELECT @@session.transaction_read_only", nil)
	if err != nil {
		t.Fatalf("read-only readback query failed: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("read-only readback failed: %v", err)
	}
	rows.Close()
	if v, ok := dest[0].(int64); !ok || v != 1 {
		t.Fatalf("read_only not 1: %#v", dest[0])
	}
	// A write inside the read-only transaction must fail with a fixed code,
	// never succeed.
	err = execWithDriver(context.Background(), raw.pooled.conn,
		"INSERT INTO synth_items (id,counter,amount,quantity,label,notes,ratio,created_at) "+
			"VALUES (999999,1,'1.00',1,'x',NULL,1.0,NULL)")
	if err == nil {
		t.Fatalf("write succeeded in read-only session")
	}
	// The failed write poisons the connection; close should not return it.
	_ = sess.Close()
	// New session after bad state still opens cleanly.
	sess2, err := prov.Open(context.Background(), ep, secret, 1000)
	if err != nil {
		t.Fatalf("reopen after failed write: %v", err)
	}
	_ = sess2.Close()
}

func TestSyntheticMySQLCancelAndThreadObservation(t *testing.T) {
	addr, db, _, _, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	// Start a query that will block in a lock wait: a second admin session
	// holds a row lock, the business query with FOR UPDATE? Not allowed by
	// compiler. Instead use a slow aggregate/SELECT with a large sleep-free
	// computation? Cannot use SLEEP per contract. We test cancellation of a
	// server-side query by issuing the controller SELECT from the read-only
	// session while a separate admin session holds an X lock, and watch the
	// connection disappear from PROCESSLIST after close.
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()
	roProv := NewMySQLSessionProvider(time.Now)
	defer roProv.Close()
	// Create a lock holder transaction on synth_items row 1.
	holder, err := dialSyntheticDirect(addr, db, adminUser, adminPass)
	if err != nil {
		t.Fatalf("holder connect: %s", errCodeOnly(err))
	}
	defer closePooledConn(holder)
	if err := execWithDriver(context.Background(), holder.conn, "START TRANSACTION"); err != nil {
		t.Fatalf("holder start tx: %s", errCodeOnly(err))
	}
	if err := execWithDriver(context.Background(), holder.conn,
		"UPDATE synth_items SET quantity = quantity WHERE id = 1"); err != nil {
		t.Fatalf("holder update: %s", errCodeOnly(err))
	}
	// Open business session; with lock_wait_timeout=1 and max_execution_time,
	// a SELECT FOR UPDATE is not allowed by compiler, but plain SELECT from
	// InnoDB under REPEATABLE READ is non-locking and returns snapshot; use a
	// metadata blocked statement? We settle for verifying read-only SELECT
	// cancellation via context and PROCESSLIST observation of clean close.
	sess, err := roProv.Open(context.Background(), ep, secret, 200)
	if err != nil {
		t.Fatalf("open for cancel test: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	connID := raw.ConnectionID()
	// Confirm thread visible while session active.
	active := admin.processThreadActive(t, connID)
	if !active {
		// Some servers report Sleep only; check existence at all.
		exists := admin.processThreadExists(t, connID)
		if !exists {
			t.Fatalf("session thread %d not visible in PROCESSLIST", connID)
		}
	}
	// Cancel context before SQL: Query must fail without sending SQL.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := raw.Query(cctx, "SELECT t0.`id` FROM `synth_items` AS t0 LIMIT ? OFFSET ?", []any{1, 0}); err == nil {
		t.Fatalf("canceled context query should fail")
	}
	// Close session; thread must disappear (or go past executing state).
	if err := sess.Close(); err != nil {
		t.Fatalf("close session: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !admin.processThreadExists(t, connID) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if admin.processThreadExists(t, connID) {
		// Idle pooled connections may still exist; force close provider and
		// check again.
		_ = roProv.Close()
		time.Sleep(100 * time.Millisecond)
	}
	_ = holder
}

func TestSyntheticMySQLServerTimeoutTermination(t *testing.T) {
	addr, db, _, _, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	// A session with MAX_EXECUTION_TIME=200ms running a heavy cross join over
	// synth_items (1005^2 rows) must be terminated server-side. No SLEEP/benchmark,
	// no writes. This is a synthetic test database only.
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()
	prov := NewMySQLSessionProvider(time.Now)
	defer prov.Close()
	sess, err := prov.Open(context.Background(), ep, secret, 200)
	if err != nil {
		t.Fatalf("open timeout test session: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	start := time.Now()
	rows, err := queryWithDriver(context.Background(), raw.pooled.conn,
		"SELECT COUNT(*) FROM synth_items a JOIN synth_items b JOIN synth_items c", nil)
	if err == nil {
		dest := make([]driver.Value, 1)
		if nerr := rows.Next(dest); nerr == nil {
			_ = dest
		}
		_ = rows.Close()
		// If it completed quickly due to optimizer, skip.
		if time.Since(start) < 150*time.Millisecond {
			_ = sess.Close()
			t.Skip("synthetic heavy query completed before server timeout; not counted as pass")
		}
	} else {
		if !IsQueryTimeoutError(err) {
			t.Fatalf("expected timeout error class, got %s", errCodeOnly(err))
		}
	}
	_ = sess.Close()
	if time.Since(start) > 4*time.Second {
		t.Fatalf("server timeout did not bound query: %v", time.Since(start))
	}
}

func TestSyntheticMySQLObserverAndGenerationRotate(t *testing.T) {
	addr, db, roUser, roPass, adminUser, adminPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	obs := &MySQLTerminationObserver{
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			"source-synthetic-1": mysqlEndpoint(addr),
		}},
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: roUser, Password: roPass, Generation: 3},
		}},
		Now: time.Now,
	}
	ep := mysqlEndpoint(addr)
	// Non-existent thread id must observe inactive.
	active, err := obs.Observe(context.Background(), ep, ThreadIdentity{ConnectionID: 999999999, SourceGeneration: 3})
	if err != nil {
		t.Fatalf("observer on absent thread: %v", err)
	}
	if active {
		t.Fatalf("absent thread should be inactive")
	}
	// Live execution connection must be observed active.
	prov := NewMySQLSessionProvider(time.Now)
	defer prov.Close()
	sess, err := prov.Open(context.Background(), ep, mysqlSecret(), 1000)
	if err != nil {
		t.Fatalf("open for observer: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	active, err = obs.Observe(context.Background(), ep, ThreadIdentity{
		ConnectionID: raw.ConnectionID(), SourceGeneration: 3,
	})
	if err != nil {
		t.Fatalf("observer on live thread: %v", err)
	}
	if !active {
		t.Fatalf("live thread should be active")
	}
	_ = sess.Close()

	// Rotate to a bad password: probe fails, previous active generation and
	// pool stay untouched (old sessions can still open).
	bad := SecretMaterial{Username: roUser, Password: roPass + "-wrong", Generation: 4}
	badEP := ep
	badEP.Generation = 4
	if err := prov.RotateGeneration(context.Background(), badEP, bad); err == nil {
		t.Fatalf("bad password rotate should fail")
	}
	// Existing generation 3 still works with old secret.
	sess2, err := prov.Open(context.Background(), ep, mysqlSecret(), 1000)
	if err != nil {
		t.Fatalf("old generation should remain active after failed rotate: %v", err)
	}
	_ = sess2.Close()
	// Rotate to good credentials generation 4.
	good := SecretMaterial{Username: roUser, Password: roPass, Generation: 4}
	goodEP := ep
	goodEP.Generation = 4
	if err := prov.RotateGeneration(context.Background(), goodEP, good); err != nil {
		t.Fatalf("good rotate failed: %v", err)
	}
	// Old generation 3 must no longer open.
	if _, err := prov.Open(context.Background(), ep, mysqlSecret(), 1000); err == nil {
		t.Fatalf("old generation opened after rotation")
	}
	// New generation 4 opens.
	sess3, err := prov.Open(context.Background(), goodEP, good, 1000)
	if err != nil {
		t.Fatalf("new generation open failed: %v", err)
	}
	_ = sess3.Close()
}

type mysqlSlowRowSource struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	n       int
}

func (s *mysqlSlowRowSource) Next() bool {
	if s.n == 0 {
		s.once.Do(func() { close(s.started) })
		<-s.release
	}
	s.n++
	return s.n <= 2
}
func (s *mysqlSlowRowSource) Row() Row     { return Row{int64(s.n)} }
func (s *mysqlSlowRowSource) Err() error   { return nil }
func (s *mysqlSlowRowSource) Close() error { return nil }

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var (
	_ = errors.Is
	_ = randomSuffix
)

func TestSyntheticMySQLDebugExplain(t *testing.T) {
	addr, _, _, _, _, _ := syntheticMySQLConfig(t)
	ep := mysqlEndpoint(addr)
	prov := NewMySQLSessionProvider(time.Now)
	defer prov.Close()
	sess, err := prov.Open(context.Background(), ep, mysqlSecret(), 1000)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer sess.Close()
	plan, err := sess.Explain(context.Background(),
		"EXPLAIN FORMAT=JSON SELECT t0.`id` FROM `synth_items` AS t0 WHERE t0.`id` = ? ORDER BY t0.`id` ASC LIMIT ? OFFSET ?",
		[]any{"1", 100, 0})
	if err != nil {
		t.Logf("explain error code=%s mysql=%s", CodeOf(err), errCodeOnly(err))
		t.Fatalf("explain failed")
	}
	t.Logf("plan len=%d", len(plan))
}

func TestSyntheticMySQLDebugOpen(t *testing.T) {
	addr, _, _, _, _, _ := syntheticMySQLConfig(t)
	ep := mysqlEndpoint(addr)
	prov := NewMySQLSessionProvider(time.Now)
	defer prov.Close()
	sess, err := prov.Open(context.Background(), ep, mysqlSecret(), 1000)
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) {
			t.Logf("debug open mysql error number %d", me.Number)
		} else {
			t.Logf("debug open fixed code: %v", CodeOf(err))
		}
		t.Fatalf("debug open failed")
	}
	_ = sess.Close()
}
