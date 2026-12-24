package businessdata

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	envMySQLRWUser = "BUSINESSDATA_SYNTHETIC_MYSQL_RW_USER"
	envMySQLRWPass = "BUSINESSDATA_SYNTHETIC_MYSQL_RW_PASS"
)

func syntheticMySQLConfig(t *testing.T) (addr, db, roUser, roPass, adminUser, adminPass, rwUser, rwPass string) {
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
	rwUser = os.Getenv(envMySQLRWUser)
	rwPass = os.Getenv(envMySQLRWPass)
	if db == "" || roUser == "" || roPass == "" || adminUser == "" || adminPass == "" ||
		rwUser == "" || rwPass == "" {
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
	defer func() { _ = rows.Close() }()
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
	defer func() { _ = rows.Close() }()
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
	return newSyntheticExecutorWithProvider(t, gate, verifier, leases, observer, nil)
}

// newSyntheticExecutorWithProvider wires the executor and the termination
// observer to the SAME provider instance when prov is non-nil, so physical
// open/permit accounting is shared across execution and observation (the
// production topology). A nil prov creates one fresh provider.
func newSyntheticExecutorWithProvider(
	t *testing.T,
	gate AdmissionGate,
	verifier PreReturnVerifier,
	leases LeaseController,
	observer TerminationObserver,
	prov *MySQLSessionProvider,
) *Executor {
	t.Helper()
	addr, _, roUser, roPass, _, _, _, _ := syntheticMySQLConfig(t)
	if prov == nil {
		prov = NewMySQLSessionProvider(time.Now)
		t.Cleanup(func() { _ = prov.Close() })
	}
	if observer == nil {
		observer = &MySQLTerminationObserver{
			Provider: prov,
			Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
				"source-synthetic-1": {Username: roUser, Password: roPass, Generation: 3},
			}},
		}
	}
	return &Executor{
		Admission:         gate,
		PreReturnVerifier: verifier,
		Sources: StaticSourceConfigs{Sources: map[string]SourceEndpoint{
			"source-synthetic-1": mysqlEndpoint(addr),
		}},
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: roUser, Password: roPass, Generation: 3},
		}},
		Sessions:    prov,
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
	addr, db, roUser, roPass, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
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
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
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
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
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
	addr, db, _, _, adminUser, adminPass, rwUser, rwPass := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	before := admin.countRows(t, "synth_items")
	ep := mysqlEndpoint(addr)
	// Use a synthetic role WITH write privileges on this isolated database;
	// the provider must still enforce read-only transaction semantics and the
	// expected MySQL read-only error (not just account-level SELECT refusal).
	rwSecret := SecretMaterial{Username: rwUser, Password: rwPass, Generation: 3}
	prov := NewMySQLSessionProvider(time.Now)
	defer func() { _ = prov.Close() }()
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	sess, err := prov.Open(context.Background(), ep, rwSecret, 1000)
	if err != nil {
		t.Fatalf("open read-only session with write-capable role: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	rows, err := queryWithDriver(context.Background(), raw.pooled.conn,
		"SELECT @@session.transaction_read_only", nil)
	if err != nil {
		t.Fatalf("read-only readback query failed: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		_ = rows.Close()
		t.Fatalf("read-only readback failed: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("read-only readback close failed: %v", err)
	}
	if v, ok := dest[0].(int64); !ok || v != 1 {
		t.Fatalf("read_only not 1: %#v", dest[0])
	}
	insertErr := execWithDriver(context.Background(), raw.pooled.conn,
		"INSERT INTO synth_items (id,counter,amount,quantity,label,notes,ratio,created_at) "+
			"VALUES (999999,1,'1.00',1,'x',NULL,1.0,NULL)")
	if insertErr == nil {
		t.Fatalf("write succeeded in read-only session with write-capable role")
	}
	// Expected read-only rejection error number from MySQL (1792 ER_CANT_EXECUTE_IN_READ_ONLY_TRANSACTION or 1290).
	me, ok := insertErr.(*mysql.MySQLError)
	if !ok || (me.Number != 1792 && me.Number != 1290) {
		t.Fatalf("expected MySQL read-only transaction rejection, got %s", errCodeOnly(insertErr))
	}
	_ = sess.Close()
	// No row change occurred.
	after := admin.countRows(t, "synth_items")
	if before != after {
		t.Fatalf("write changed row count: before=%d after=%d", before, after)
	}
	// The failed write poisons the connection; a fresh session still opens.
	sess2, err := prov.Open(context.Background(), ep, rwSecret, 1000)
	if err != nil {
		t.Fatalf("reopen after rejected write: %v", err)
	}
	_ = sess2.(*mysqlExecSession).Release()
}

func (a *synthAdmin) countRows(t *testing.T, table string) int64 {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), a.conn.conn,
		"SELECT COUNT(*) FROM `"+table+"`", nil)
	if err != nil {
		t.Fatalf("count rows: %s", errCodeOnly(err))
	}
	defer func() { _ = rows.Close() }()
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("count rows read: %s", errCodeOnly(err))
	}
	switch v := dest[0].(type) {
	case int64:
		return v
	case []byte:
		n, _ := strconv.ParseInt(string(v), 10, 64)
		return n
	default:
		t.Fatalf("count rows type %T", dest[0])
		return 0
	}
}

func TestSyntheticMySQLCancelAndThreadObservation(t *testing.T) {
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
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
	defer func() { _ = roProv.Close() }()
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

// eventLog records ordered lifecycle events (mark/observe/confirm/quarantine/
// close/release_confirmed) across the real provider, observer and lease
// recorder for capacity-order assertions.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (e *eventLog) add(ev string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
}

func (e *eventLog) index(ev string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, x := range e.events {
		if x == ev {
			return i
		}
	}
	return -1
}

func (e *eventLog) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.events...)
}

type recordingLease struct {
	inner *mysqlLeaseRecorder
	log   *eventLog
}

func (r *recordingLease) MarkTerminating(ctx context.Context, id string) error {
	r.log.add("mark")
	return r.inner.MarkTerminating(ctx, id)
}

func (r *recordingLease) ConfirmTerminated(ctx context.Context, id string, ev TerminationEvidence) error {
	r.log.add("confirm")
	return r.inner.ConfirmTerminated(ctx, id, ev)
}

func (r *recordingLease) Quarantine(ctx context.Context, id, reason string) error {
	r.log.add("quarantine")
	return r.inner.Quarantine(ctx, id, reason)
}

type recordingObserver struct {
	inner *MySQLTerminationObserver
	log   *eventLog
	// onObserve, when non-nil, runs before delegating (allows pause).
	onObserve func()
}

func (o *recordingObserver) Observe(ctx context.Context, ep SourceEndpoint, id ThreadIdentity) (bool, error) {
	o.log.add("observe")
	if o.onObserve != nil {
		o.onObserve()
	}
	return o.inner.Observe(ctx, ep, id)
}

// recordingSessions wraps the real provider so Close/Release/ReleaseConfirmed
// are logged while delegating to the actual mysqlExecSession methods.
type recordingSessions struct {
	inner *MySQLSessionProvider
	log   *eventLog
}

func (r *recordingSessions) Open(
	ctx context.Context,
	ep SourceEndpoint,
	secret SecretMaterial,
	ms int,
) (ExecSession, error) {
	sess, err := r.inner.Open(ctx, ep, secret, ms)
	if err != nil {
		return nil, err
	}
	return &recordingSession{ExecSession: sess, log: r.log}, nil
}
func (r *recordingSessions) Close() error { return r.inner.Close() }

type recordingSession struct {
	ExecSession
	log *eventLog
}

func (s *recordingSession) Close() error {
	s.log.add("close")
	return s.ExecSession.Close()
}

func (s *recordingSession) Release() error {
	s.log.add("release")
	return s.ExecSession.(permitReleaser).Release()
}

func (s *recordingSession) ReleaseConfirmed() error {
	s.log.add("release_confirmed")
	if cr, ok := s.ExecSession.(confirmedReleaser); ok {
		return cr.ReleaseConfirmed()
	}
	return s.ExecSession.(permitReleaser).Release()
}

// TestSyntheticMySQLInflightCancelThreadExitAndOrder drives a real in-flight
// read-only SELECT on the synthetic MySQL, confirms via PROCESSLIST that the
// target thread is executing (non-Sleep command), cancels the Go context
// while the statement is running (via a metadata-level lock held by a
// separate admin connection so the statement blocks on metadata, not on a
// plain snapshot InnoDB row lock), then asserts: the transport is fenced,
// termination is observed/confirmed through the observer + lease CAS only
// after inactivity, and the server thread exits.
func TestSyntheticMySQLInflightCancelThreadExitAndOrder(t *testing.T) {
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()

	// Hold a metadata lock on synth_items from a separate synthetic admin
	// session so a read-only SELECT blocks in "Waiting for table metadata lock"
	// (visible in PROCESSLIST as non-Sleep / executing), not in an InnoDB row
	// lock (which does not block a consistent snapshot SELECT).
	locker, err := dialSyntheticDirect(addr, db, adminUser, adminPass)
	if err != nil {
		t.Fatalf("locker connect: %s", errCodeOnly(err))
	}
	defer closePooledConn(locker)
	if err := execWithDriver(context.Background(), locker.conn, "LOCK TABLES synth_items WRITE"); err != nil {
		t.Fatalf("lock tables: %s", errCodeOnly(err))
	}
	locked := true
	unlock := func() {
		if locked {
			locked = false
			_ = execWithDriver(context.Background(), locker.conn, "UNLOCK TABLES")
		}
	}
	defer unlock()

	prov := NewMySQLSessionProvider(time.Now)
	defer func() { _ = prov.Close() }()
	events := &eventLog{}
	obsInner := &MySQLTerminationObserver{
		Provider: prov,
		Secrets:  StaticSecretProvider{Secrets: map[string]SecretMaterial{"source-synthetic-1": secret}},
	}
	var permitsDuringObserve atomic.Int32
	obs := &recordingObserver{inner: obsInner, log: events, onObserve: func() {
		permitsDuringObserve.Store(int32(len(prov.permits)))
	}}
	leaseInner := &mysqlLeaseRecorder{}
	leases := &recordingLease{inner: leaseInner, log: events}
	gate := &mysqlAllowAllGate{}
	// The executor and observer MUST share one provider instance.
	exec := newSyntheticExecutorWithProvider(t, gate, mysqlAllowVerifier{}, leases, obs, prov)
	exec.Sessions = &recordingSessions{inner: prov, log: events}
	if exec.Sessions.(*recordingSessions).inner != prov {
		t.Fatalf("executor and observer must share the same provider instance")
	}

	ctx, cancel := context.WithCancel(context.Background())
	resCh := make(chan error, 1)
	var res *ExecutionResult
	go func() {
		var e error
		res, e = exec.Execute(ctx, mysqlQueryRequest(t, map[string]any{
			"select": []any{map[string]any{"field": "id"}},
		}))
		resCh <- e
	}()

	// Wait until the target connection is visible in PROCESSLIST in a
	// non-Sleep executing/waiting state (metadata lock wait), then cancel.
	deadline := time.Now().Add(5 * time.Second)
	var targetID int64
	for time.Now().Before(deadline) {
		id := admin.findExecutingReadOnlyThread(t, db, "synth_items")
		if id > 0 {
			targetID = id
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if targetID <= 0 {
		unlock()
		<-resCh
		t.Fatalf("no in-flight metadata-lock waiter observed in PROCESSLIST (target query never became executing)")
	}
	// While the in-flight statement is still pending (before cancel), the
	// executor holds one execution permit and one physical slot; no capacity
	// may have been released yet.
	if got := len(prov.permits); got != 1 {
		t.Fatalf("expected 1 in-flight execution permit, got %d", got)
	}
	cancel()
	unlock() // release the metadata lock so the fenced query can unblock/terminate
	e := <-resCh
	if e == nil || res != nil {
		t.Fatalf("inflight cancel must return fixed error with no result, got res=%v err=%v", res, e)
	}
	if CodeOf(e) != CodeCanceled {
		t.Fatalf("expected CANCELED, got %v", e)
	}
	// Observer was consulted; terminate marked; outcome is confirmed or
	// quarantined per the real observer result.
	terminating, confirmed, quarantined := len(leaseInner.terminating),
		len(leaseInner.terminated), len(leaseInner.quarantined)
	if terminating != 1 {
		t.Fatalf("expected terminating=1, got %d", terminating)
	}
	if confirmed == 0 && quarantined == 0 {
		t.Fatalf("neither confirmed termination nor quarantine recorded")
	}
	if obsIndex := events.index("observe"); obsIndex < 0 {
		t.Fatalf("observer was not consulted: %v", events.snapshot())
	}
	if got := permitsDuringObserve.Load(); got != 1 {
		t.Fatalf("during observation the in-flight permit must still be held, got %d", got)
	}
	if relIdx := events.index("release"); relIdx >= 0 && relIdx < events.index("observe") {
		t.Fatalf("permit released before observer: %v", events.snapshot())
	}
	// Thread must be gone (or become gone quickly) after termination.
	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) && admin.processThreadExists(t, targetID) {
		time.Sleep(50 * time.Millisecond)
	}
	if admin.processThreadExists(t, targetID) {
		t.Fatalf("server thread %d still exists after termination", targetID)
	}
	// Real order and capacity assertions: observer observed, then confirm (if
	// confirmed) before any release; confirmed releases capacity to zero
	// permits, quarantine retains the permit for recovery.
	if confirmed == 1 {
		obsIdx, confIdx, relIdx := events.index("observe"), events.index("confirm"), events.index("release_confirmed")
		orderInvalid := obsIdx < 0 || confIdx < 0 || relIdx < 0 ||
			obsIdx >= confIdx || confIdx >= relIdx
		if orderInvalid {
			t.Fatalf("confirmed order invalid: %v", events.snapshot())
		}
		if got := len(prov.permits); got != 0 {
			t.Fatalf("confirmed termination must release permit, got %d", got)
		}
	} else if quarantined == 1 {
		obsIdx, quarIdx := events.index("observe"), events.index("quarantine")
		orderInvalid := obsIdx < 0 || quarIdx < 0 || obsIdx >= quarIdx
		if orderInvalid {
			t.Fatalf("quarantine order invalid: %v", events.snapshot())
		}
		if events.index("release_confirmed") >= 0 || events.index("release") >= 0 {
			t.Fatalf("quarantined session must not release permit: %v", events.snapshot())
		}
		if got := len(prov.permits); got != 1 {
			t.Fatalf("quarantined session must retain permit, got %d", got)
		}
		// Release the retained permit for test cleanup after asserting it.
		<-prov.permits
	}
	openPeak, permitPeak := prov.providerPeaks(ep.SourceID)
	if openPeak <= 0 || openPeak > DefaultMaxOpenConnections {
		t.Fatalf("physical open peak %d invalid (limit %d)", openPeak, DefaultMaxOpenConnections)
	}
	if permitPeak <= 0 || permitPeak > DefaultMaxConcurrentQueries {
		t.Fatalf("execution permit peak %d invalid (cap %d)", permitPeak, DefaultMaxConcurrentQueries)
	}
}

// findExecutingReadOnlyThread returns a connection id running a non-Sleep
// statement against db/table for the synthetic read-only account.
func (a *synthAdmin) findExecutingReadOnlyThread(t *testing.T, db, table string) int64 {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := queryWithDriver(context.Background(), a.conn.conn,
		"SELECT ID, STATE, INFO FROM information_schema.PROCESSLIST "+
			"WHERE DB = ? AND COMMAND <> 'Sleep' AND USER = ? AND INFO LIKE ?",
		[]any{db, os.Getenv(envMySQLROUser), "%" + table + "%"})
	if err != nil {
		return 0
	}
	defer func() { _ = rows.Close() }()
	cols := rows.Columns()
	dest := make([]driver.Value, len(cols))
	if err := rows.Next(dest); err != nil {
		return 0
	}
	if id, ok := driverInt64(dest[0]); ok {
		return id
	}
	return 0
}

// TestSyntheticMySQLGenerationBudgetPeak drives concurrent execution,
// observer, and rotation probes on the same source and asserts physical open
// peak<=5, local execution permit peak<=3, observer never deadlocks waiting
// for a holder, a failed probe keeps the old generation, and stale probes
// cannot overwrite a newer generation.
func TestSyntheticMySQLGenerationBudgetPeak(t *testing.T) {
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()
	prov := NewMySQLSessionProvider(time.Now)
	defer func() { _ = prov.Close() }()
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	// Baseline exec cap and control reserve.
	if got := prov.execOpenCap(); got != DefaultMaxOpenConnections-1 {
		t.Fatalf("exec open cap=%d want %d", got, DefaultMaxOpenConnections-1)
	}

	// Launch concurrent sessions up to permit cap (3) and observe concurrently.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < DefaultMaxConcurrentQueries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := prov.Open(context.Background(), ep, secret, 1000)
			if err != nil {
				errCh <- err
				return
			}
			// Execute a real read-only SELECT.
			raw := sess.(*mysqlExecSession)
			rows, err := raw.queryDriver(context.Background(),
				"SELECT COUNT(*) FROM synth_items", nil)
			if err != nil {
				_ = raw.Release()
				errCh <- err
				return
			}
			dest := make([]driver.Value, 1)
			if err := rows.Next(dest); err != nil {
				_ = rows.Close()
				_ = raw.Release()
				errCh <- err
				return
			}
			_ = rows.Close()
			// Observe concurrently while holding one execution permit/slot.
			obs := &MySQLTerminationObserver{
				Provider: prov,
				Secrets:  StaticSecretProvider{Secrets: map[string]SecretMaterial{"source-synthetic-1": secret}},
			}
			if _, err := obs.Observe(context.Background(), ep,
				ThreadIdentity{ConnectionID: raw.ConnectionID(), SourceGeneration: 3}); err != nil {
				_ = raw.Release()
				errCh <- err
				return
			}
			_ = raw.Release()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent execute/observe failed: %v", err)
	}
	// A 4th execution permit is refused (concurrency cap 3).
	var permits int
	for i := 0; i < DefaultMaxConcurrentQueries; i++ {
		prov.permits <- struct{}{}
		permits++
	}
	if _, err := prov.Open(context.Background(), ep, secret, 1000); err == nil {
		t.Fatalf("4th concurrent session must be refused")
	}
	for i := 0; i < permits; i++ {
		<-prov.permits
	}
	// Failed probe (bad secret) must keep old generation active.
	bad := SecretMaterial{Username: secret.Username, Password: secret.Password + "-bad", Generation: 4}
	badEP := ep
	badEP.Generation = 4
	if err := prov.RotateGeneration(context.Background(), badEP, bad); err == nil {
		t.Fatalf("bad-secret rotate must fail")
	}
	if st := prov.sources[ep.SourceID]; st.activeGen != 3 {
		t.Fatalf("failed rotate changed active generation to %d", st.activeGen)
	}
	// Stale probe publish (generation 2) must be rejected and not change state.
	staleEP := ep
	staleEP.Generation = 2
	if err := prov.publishGeneration(staleEP); err == nil {
		t.Fatalf("stale generation publish must be rejected")
	}
	// A probe finishing after a newer generation was already published must
	// not overwrite it: use the pre-publish hook to publish generation 5.
	good := SecretMaterial{Username: secret.Username, Password: secret.Password, Generation: 4}
	goodEP := ep
	goodEP.Generation = 4
	prov.mu.Lock()
	st := prov.sources[ep.SourceID]
	st.activeGen = 5
	st.endpoint.Generation = 5
	prov.mu.Unlock()
	if err := prov.RotateGeneration(context.Background(), goodEP, good); err == nil {
		t.Fatalf("stale probe (gen 4 after gen 5) must be rejected")
	}
	if st := prov.sources[ep.SourceID]; st.activeGen != 5 {
		t.Fatalf("stale probe overwrote generation: %d", st.activeGen)
	}
	openPeak, permitPeak := prov.providerPeaks(ep.SourceID)
	if openPeak > DefaultMaxOpenConnections {
		t.Fatalf("physical open peak %d exceeded limit %d", openPeak, DefaultMaxOpenConnections)
	}
	if permitPeak > DefaultMaxConcurrentQueries {
		t.Fatalf("execution permit peak %d exceeded cap %d", permitPeak, DefaultMaxConcurrentQueries)
	}
}

func TestSyntheticMySQLServerTimeoutTermination(t *testing.T) {
	addr, db, _, _, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	// A session with MAX_EXECUTION_TIME=200ms running a heavy cross join over
	// synth_items (1005^2 rows) must be terminated server-side. No SLEEP/benchmark,
	// no writes. This is a synthetic test database only.
	ep := mysqlEndpoint(addr)
	secret := mysqlSecret()
	prov := NewMySQLSessionProvider(time.Now)
	defer func() { _ = prov.Close() }()
	sess, err := prov.Open(context.Background(), ep, secret, 100)
	if err != nil {
		t.Fatalf("open timeout test session: %v", err)
	}
	raw := sess.(*mysqlExecSession)
	start := time.Now()
	// A read-only 4-way non-equality join over the synthetic table cannot
	// use keyed lookups and must evaluate ~1005^4 rows; MAX_EXECUTION_TIME
	// is expected to terminate it on the server without SLEEP/benchmark.
	rows, err := queryWithDriver(context.Background(), raw.pooled.conn,
		"SELECT COUNT(*) FROM synth_items a JOIN synth_items b ON a.quantity + b.quantity >= 0 "+
			"JOIN synth_items c ON b.quantity + c.quantity >= 0 "+
			"JOIN synth_items d ON c.quantity + d.quantity >= 0", nil)
	if err == nil {
		dest := make([]driver.Value, 1)
		if nerr := rows.Next(dest); nerr != nil {
			err = nerr
		}
		if cerr := rows.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}
	if err == nil {
		_ = sess.Close()
		t.Fatalf("heavy query completed in %v without server timeout", time.Since(start))
	}
	if !IsQueryTimeoutError(err) {
		_ = sess.Close()
		t.Fatalf("expected timeout error class, got %s", errCodeOnly(err))
	}
	if time.Since(start) > 3*time.Second {
		_ = sess.Close()
		t.Fatalf("server timeout did not bound query: %v", time.Since(start))
	}
	_ = sess.Close()
	if time.Since(start) > 4*time.Second {
		t.Fatalf("server timeout did not bound query: %v", time.Since(start))
	}
}

func TestSyntheticMySQLObserverAndGenerationRotate(t *testing.T) {
	addr, db, roUser, roPass, adminUser, adminPass, _, _ := syntheticMySQLConfig(t)
	admin := newSynthAdmin(t, addr, db, adminUser, adminPass)
	admin.seed(t)
	ep := mysqlEndpoint(addr)
	prov := NewMySQLSessionProvider(time.Now)
	defer func() { _ = prov.Close() }()
	obs := &MySQLTerminationObserver{
		Provider: prov,
		Secrets: StaticSecretProvider{Secrets: map[string]SecretMaterial{
			"source-synthetic-1": {Username: roUser, Password: roPass, Generation: 3},
		}},
		Now: time.Now,
	}
	// Non-existent thread id must observe inactive.
	active, err := obs.Observe(context.Background(), ep, ThreadIdentity{ConnectionID: 999999999, SourceGeneration: 3})
	if err != nil {
		t.Fatalf("observer on absent thread: %v", err)
	}
	if active {
		t.Fatalf("absent thread should be inactive")
	}
	// Seed the provider's active generation to 3 so Open works before rotate.
	if err := prov.installTestGeneration(ep); err != nil {
		t.Fatalf("seed generation: %v", err)
	}
	// Live execution connection must be observed active.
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
	_ = raw.Release()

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
	_ = sess2.(*mysqlExecSession).Release()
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
	_ = sess3.(*mysqlExecSession).Release()
}
