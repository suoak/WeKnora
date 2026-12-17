package access_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	d1EngineChildEnv     = "WEKNORA_D1_ENGINE_CHILD"
	d1EngineMarker       = "D1_ENGINE_CHILD_RECEIPT:"
	d1EnginePayloadBytes = 8 << 20
	d1EngineHeapBytes    = 4 << 20
	d1EngineFileBytes    = 32 << 20
	d1EngineLogBytes     = 1 << 20
)

type d1EngineReceipt struct {
	Case                                                               string
	TargetTable, TargetColumn                                          string
	PayloadBytes, HeapBytes, FileBytes                                 int64
	StorageClass                                                       string
	Queries, DriverQueries, RegisteredRows, HeaderCount, MaterialCount uint64
	Lifetimes                                                          uint8
	Observed                                                           int
	OldSQLiteCode                                                      int
	Elapsed                                                            string
}

// Diagnostic enums classify observations only; they never participate in
// native admission or authority. Neither templates nor arguments are retained.
type d1EngineStage uint8

const (
	d1EngineUnknown d1EngineStage = iota
	d1EngineEncodingProfile
	d1EngineOctetProfile
	d1EngineBasicHeader
	d1EngineKBHeader
	d1EngineClockHeader
	d1EngineAdditionHeader
	d1EngineKBMaterial
	d1EngineDocumentMaterial
)

func d1EngineClassify(q string) d1EngineStage {
	switch {
	case q == "PRAGMA encoding":
		return d1EngineEncodingProfile
	case q == "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length'":
		return d1EngineOctetProfile
	case strings.HasPrefix(q, "SELECT knowledge_bases.id AS id,"):
		return d1EngineKBMaterial
	case strings.HasPrefix(q, "SELECT knowledges.id AS id,"):
		return d1EngineDocumentMaterial
	case strings.Contains(q, "octet_length") && strings.Contains(q, "raw_version") && strings.Contains(q, "knowledge_bases"):
		return d1EngineKBHeader
	case strings.Contains(q, "octet_length") && strings.Contains(q, "knowledge_base_content_clocks"):
		return d1EngineClockHeader
	case strings.Contains(q, "octet_length") && strings.Contains(q, "created_at") && strings.Contains(q, "knowledges") && !strings.Contains(q, "raw_version"):
		return d1EngineAdditionHeader
	case strings.Contains(q, "octet_length") && (strings.Contains(q, "FROM users") || strings.Contains(q, "FROM tenant_members") || strings.Contains(q, "FROM tenants")):
		return d1EngineBasicHeader
	default:
		return d1EngineUnknown
	}
}

type d1EngineAttempt struct {
	Sequence      uint64
	Stage         d1EngineStage
	SQLBytes      int
	SQLSHA256     [32]byte
	QueryReturned bool
	QueryFailed   bool
	NextCalls     uint64
	RowsReturned  uint64
	EOF           bool
	CloseReturned bool
	CloseFailed   bool
}

type d1EngineNativeError struct {
	Present      bool
	Sequence     uint64
	Stage        d1EngineStage
	SQLBytes     int
	SQLSHA256    [32]byte
	Boundary     uint8 // 1 QueryContext, 2 Next, 3 Close
	Code         int
	ExtendedCode int
}

type d1EngineTraceSnapshot struct {
	Attempts uint64
	Recent   [8]d1EngineAttempt
	First    d1EngineNativeError
}

type d1EngineTrace struct {
	mu       sync.Mutex
	armed    bool
	snapshot d1EngineTraceSnapshot
}

func (d *d1EngineTrace) arm() {
	d.mu.Lock()
	d.armed = true
	d.mu.Unlock()
}

func (d *d1EngineTrace) begin(q string) d1EngineAttempt {
	// Hash/enum work runs without the ring mutex. No SQL or args escape.
	e := d1EngineAttempt{Stage: d1EngineClassify(q), SQLBytes: len(q), SQLSHA256: sha256.Sum256([]byte(q))}
	d.mu.Lock()
	if d.armed {
		d.snapshot.Attempts++
		e.Sequence = d.snapshot.Attempts
		d.snapshot.Recent[(e.Sequence-1)%8] = e
	}
	d.mu.Unlock()
	return e
}

func (d *d1EngineTrace) finish(e d1EngineAttempt, boundary uint8, err error) {
	if e.Sequence == 0 {
		return
	}
	var native sqlite3.Error
	isNative := errors.As(err, &native)
	d.mu.Lock()
	if isNative && !d.snapshot.First.Present {
		d.snapshot.First = d1EngineNativeError{Present: true, Sequence: e.Sequence, Stage: e.Stage, SQLBytes: e.SQLBytes, SQLSHA256: e.SQLSHA256, Boundary: boundary, Code: int(native.Code), ExtendedCode: int(native.ExtendedCode)}
	}
	slot := &d.snapshot.Recent[(e.Sequence-1)%8]
	if slot.Sequence == e.Sequence {
		switch boundary {
		case 1:
			slot.QueryReturned, slot.QueryFailed = true, err != nil
		case 2:
			slot.NextCalls++
			if err == nil {
				slot.RowsReturned++
			}
			if err == io.EOF {
				slot.EOF = true
			}
		case 3:
			slot.CloseReturned, slot.CloseFailed = true, err != nil
		}
	}
	d.mu.Unlock()
}

func (d *d1EngineTrace) copy() d1EngineTraceSnapshot {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshot
}

type d1EngineConnector struct {
	dsn   string
	trace *d1EngineTrace
	plan  *d1EnginePlanCapture
}

func (c d1EngineConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c d1EngineConnector) Connect(context.Context) (driver.Conn, error) {
	raw, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return raw, err
	}
	if native, ok := raw.(*sqlite3.SQLiteConn); ok {
		return &d1EngineConn{SQLiteConn: native, trace: c.trace, plan: c.plan}, nil
	}
	return raw, nil // Unknown concrete driver is forwarded without fabrication.
}

// Concrete embedding retains SQLite's optional interfaces unchanged.
type d1EngineConn struct {
	*sqlite3.SQLiteConn
	trace *d1EngineTrace
	plan  *d1EnginePlanCapture
}

func (c *d1EngineConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if c.plan != nil {
		if intercepted, err := c.plan.intercept(q, args); intercepted {
			return nil, err // Plan-only mode never executes the target SELECT.
		}
	}
	e := c.trace.begin(q)
	rows, err := c.SQLiteConn.QueryContext(ctx, q, args)
	c.trace.finish(e, 1, err)
	if native, ok := rows.(*sqlite3.SQLiteRows); ok {
		return &d1EngineRows{SQLiteRows: native, trace: c.trace, attempt: e}, err
	}
	return rows, err
}

var errD1EnginePlanCaptured = errors.New("plan-only KB header intercepted before execution")
var errD1EnginePlanMismatch = errors.New("plan-only unexpected statement or binding shape")

const d1EngineExpectedKBHash = "d7e6bed22f9fc4ccfbadc7f11d505e7bdf55abf234d65da6119ad6588f48b012"

// Pin the complete candidate observed at the real driver boundary. Only the28
// closed type expressions changed from the immutable old6020-byte SQL above;
// the separate original version_class CASE typeof expression remains intact.
func d1EngineCandidateKBQuery(q string) bool {
	const oldTail = ") IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END"
	const newTail = ") WHEN 'null' THEN 0 WHEN 'integer' THEN 0 WHEN 'real' THEN 0 WHEN 'text' THEN 0 WHEN 'blob' THEN 0 ELSE 1 END"
	closed := regexp.MustCompile(`CASE typeof\((knowledge_bases\.[a-z_]+)` + regexp.QuoteMeta(newTail))
	if len(closed.FindAllStringIndex(q, -1)) != 28 || len(q) != 7224 ||
		fmt.Sprintf("%x", sha256.Sum256([]byte(q))) != "0d5059e90f648d489871b43e1998bf66f67893bb1510df302c61c92b5ba50d82" {
		return false
	}
	prior := closed.ReplaceAllString(q, "CASE WHEN typeof(${1}"+oldTail)
	return len(prior) == 6020 && fmt.Sprintf("%x", sha256.Sum256([]byte(prior))) == d1EngineExpectedKBHash
}

// Private test memory only. The exact emitted placeholder template and its
// fixed synthetic bindings are never printed or exposed through a source API.
type d1EnginePlanCapture struct {
	mu       sync.Mutex
	armed    bool
	captured bool
	mismatch bool
	bytes    int
	hash     [32]byte
	query    string
	args     []any
}

func (p *d1EnginePlanCapture) intercept(q string, args []driver.NamedValue) (bool, error) {
	p.mu.Lock()
	armed := p.armed
	p.mu.Unlock()
	if !armed {
		return false, nil
	}
	stage := d1EngineClassify(q)
	if stage == d1EngineEncodingProfile || stage == d1EngineOctetProfile {
		return false, nil // Only the ordinary fixed owner profile reads execute.
	}
	hash := sha256.Sum256([]byte(q))
	valid := stage == d1EngineKBHeader && d1EngineCandidateKBQuery(q) && len(args) <= 64
	var copied []any
	if valid {
		copied = make([]any, len(args))
		for i, arg := range args {
			if arg.Name != "" || arg.Ordinal != i+1 {
				valid = false
				break
			}
			switch value := arg.Value.(type) {
			case string:
				if len(value) > 256 {
					valid = false
				}
			case nil, int64, float64, bool:
			default:
				valid = false
			}
			copied[i] = arg.Value
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bytes, p.hash = len(q), hash
	if !valid || p.captured {
		p.mismatch = true
		return true, errD1EnginePlanMismatch
	}
	p.captured, p.query, p.args = true, q, copied
	return true, errD1EnginePlanCaptured
}

type d1EngineOpcode struct {
	Address        int
	Opcode         string
	P1, P2, P3, P5 int
	P4Bytes        int
	P4SHA256       [32]byte
	Builtin        uint8 // 1 octet_length, 2 typeof; otherwise0
}

type d1EngineQueryPlan struct {
	ID, Parent, DetailBytes int
	DetailSHA256            [32]byte
	Coroutine, Temporary    bool
}

// One small-fixture plan root only: no large update, heap PRAGMA or child.
// The target query is stopped at the real driver boundary before execution;
// EXPLAIN is issued only after genuine rollback/drain/owner release.
func TestD1EngineKBHeaderExplainSmallFixture(t *testing.T) {
	base := documentaccess.NewFromMigratedTemplate(t)
	setupPool, err := base.DB.DB()
	require.NoError(t, err)
	require.NoError(t, setupPool.Close())
	plan := &d1EnginePlanCapture{}
	pool := sql.OpenDB(d1EngineConnector{dsn: base.DB.Dialector.(*sqlite.Dialector).DSN, trace: &d1EngineTrace{}, plan: plan})
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	root := base.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool, root.Statement.ConnPool, root.Statement.DB = pool, pool, root
	f := n1RealOnDB(t, true, root)
	plan.mu.Lock()
	plan.armed = true
	plan.mu.Unlock()
	h, beginErr := access.NewNativeD1PrefixForTest(f.db, f.ctx)
	require.NoError(t, beginErr)
	t.Cleanup(func() { _ = h.Abort(nil) })
	row, captureErr := h.KB("public-kb")
	require.Nil(t, row)
	_ = h.Abort(captureErr)
	waitN1Signal(t, h.Done())
	state := h.Snapshot()
	require.False(t, state.Busy)
	require.False(t, state.Tx)
	require.False(t, state.Current)
	require.False(t, state.Pending)
	require.Zero(t, pool.Stats().InUse)
	plan.mu.Lock()
	plan.armed = false
	query, args := plan.query, plan.args
	captured, mismatch, queryBytes, queryHash := plan.captured, plan.mismatch, plan.bytes, plan.hash
	plan.mu.Unlock()
	t.Logf("plan_capture bytes=%d hash=%x captured=%t mismatch=%t owner_released=true", queryBytes, queryHash, captured, mismatch)
	require.True(t, captured)
	require.False(t, mismatch)
	require.ErrorIs(t, captureErr, errD1EnginePlanCaptured)
	require.True(t, d1EngineCandidateKBQuery(query))
	// Read only bounded schema metadata needed to identify the KB cursor/name.
	var kbRootPage int
	require.NoError(t, f.db.Raw("SELECT rootpage FROM sqlite_schema WHERE type='table' AND name='knowledge_bases'").Row().Scan(&kbRootPage))
	var nameOrdinal int
	require.NoError(t, f.db.Raw("SELECT cid FROM pragma_table_info('knowledge_bases') WHERE name='name'").Row().Scan(&nameOrdinal))
	require.Equal(t, 1, nameOrdinal)
	var queryPlan []d1EngineQueryPlan
	rows, err := f.db.Raw("EXPLAIN QUERY PLAN "+query, args...).Rows()
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		queryPlan = append(queryPlan, d1EngineQueryPlan{ID: id, Parent: parent, DetailBytes: len(detail), DetailSHA256: sha256.Sum256([]byte(detail)), Coroutine: strings.Contains(detail, "CO-ROUTINE"), Temporary: strings.Contains(detail, "TEMP B-TREE")})
		if len(queryPlan) > 2048 {
			_ = rows.Close()
			t.Fatal("bounded query-plan row cap exceeded")
		}
	}
	require.NoError(t, errors.Join(rows.Err(), rows.Close()))
	var program []d1EngineOpcode
	rows, err = f.db.Raw("EXPLAIN "+query, args...).Rows()
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var op d1EngineOpcode
		var p4, comment sql.NullString
		require.NoError(t, rows.Scan(&op.Address, &op.Opcode, &op.P1, &op.P2, &op.P3, &p4, &op.P5, &comment))
		op.P4Bytes, op.P4SHA256 = len(p4.String), sha256.Sum256([]byte(p4.String))
		if p4.String == "octet_length(1)" {
			op.Builtin = 1
		} else if p4.String == "typeof(1)" {
			op.Builtin = 2
		}
		program = append(program, op)
		if len(program) > 2048 {
			_ = rows.Close()
			t.Fatal("bounded opcode row cap exceeded")
		}
	}
	require.NoError(t, errors.Join(rows.Err(), rows.Close()))
	nameOctets, nameTypes := 0, 0
	for i, op := range program {
		require.NotContains(t, op.Opcode, "Sorter", "candidate must not add a sorter")
		require.NotEqual(t, "OpenEphemeral", op.Opcode, "closed type checks must not allocate transient btrees")
		require.NotEqual(t, "IdxInsert", op.Opcode)
		if op.Opcode == "OpenRead" && op.P2 == kbRootPage {
			for j, column := range program {
				if column.Opcode != "Column" || column.P1 != op.P1 || column.P2 != nameOrdinal {
					continue
				}
				require.Less(t, j+1, len(program))
				switch column.P5 {
				case 192:
					require.EqualValues(t, 1, program[j+1].Builtin)
					nameOctets++
				case 128:
					require.EqualValues(t, 2, program[j+1].Builtin)
					nameTypes++
				default:
					t.Fatalf("wide name column unexpectedly hydrated at opcode %d (root-open %d)", j, i)
				}
			}
		}
	}
	require.Positive(t, nameOctets)
	require.Positive(t, nameTypes)
	encoded, err := json.Marshal(struct {
		KBRootPage, NameOrdinal int
		QueryBytes              int
		QuerySHA256             [32]byte
		Plan                    []d1EngineQueryPlan
		Program                 []d1EngineOpcode
	}{kbRootPage, nameOrdinal, queryBytes, queryHash, queryPlan, program})
	require.NoError(t, err)
	require.LessOrEqual(t, len(encoded), 256<<10)
	fmt.Println("D1_ENGINE_EXPLAIN:" + string(encoded))
}

// All optional Rows metadata interfaces remain the driver's real methods.
type d1EngineRows struct {
	*sqlite3.SQLiteRows
	trace   *d1EngineTrace
	attempt d1EngineAttempt
}

func (r *d1EngineRows) Next(values []driver.Value) error {
	err := r.SQLiteRows.Next(values)
	r.trace.finish(r.attempt, 2, err)
	return err
}

func (r *d1EngineRows) Close() error {
	err := r.SQLiteRows.Close()
	r.trace.finish(r.attempt, 3, err)
	return err
}

// Bounds captured child output without blocking its pipe or hiding overflow.
type d1EngineOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *d1EngineOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := d1EngineLogBytes - b.Len()
	if len(p) > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func TestD1EngineBoundedChildren(t *testing.T) {
	for _, name := range []string{"user_text_nul", "user_blob_invalid", "kb_text_nul", "document_blob_invalid", "small_full_namespace"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestD1EngineChild$", "-test.v", "-test.count=1", "-test.timeout=80s")
			cmd.Env = append(os.Environ(), d1EngineChildEnv+"="+name)
			cmd.WaitDelay = 5 * time.Second
			var output d1EngineOutput
			cmd.Stdout = &output
			cmd.Stderr = &output
			started := time.Now()
			err := cmd.Run() // CommandContext cancels only this child; Run reaps it.
			require.NoError(t, err, "case=%s elapsed=%s child output:\n%s", name, time.Since(started), output.String())
			require.NoError(t, ctx.Err())
			require.False(t, output.overflow, "bounded child log exceeded1MiB")
			require.Contains(t, output.String(), "--- PASS: TestD1EngineChild")
			var receipts []d1EngineReceipt
			for _, line := range strings.Split(output.String(), "\n") {
				if strings.HasPrefix(line, d1EngineMarker) {
					var r d1EngineReceipt
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, d1EngineMarker)), &r))
					receipts = append(receipts, r)
				}
			}
			require.Len(t, receipts, 1, "parent must observe exactly one completed actual child receipt")
			require.Equal(t, name, receipts[0].Case)
			require.EqualValues(t, d1EngineHeapBytes, receipts[0].HeapBytes)
			t.Logf("child_exit=0 parent_elapsed=%s log_bytes=%d receipt=%+v", time.Since(started), output.Len(), receipts[0])
		})
	}
}

// Direct invocation is a helper Skip, not product acceptance; only the parent
// owns the finite child set. SQLite hard_heap_limit limits SQLite's allocator,
// not Go allocations, RSS, CPU or whole-process memory.
func TestD1EngineChild(t *testing.T) {
	name := os.Getenv(d1EngineChildEnv)
	if name == "" {
		t.Skip("isolated child only; TestD1EngineBoundedChildren owns execution")
	}
	require.Contains(t, []string{"user_text_nul", "user_blob_invalid", "kb_text_nul", "document_blob_invalid", "small_full_namespace"}, name)
	// Same canonical fixture and native services. Replace only the driver
	// delegation boundary, before composition, as existing barrier tests do.
	base := documentaccess.NewFromMigratedTemplate(t)
	setupPool, err := base.DB.DB()
	require.NoError(t, err)
	require.NoError(t, setupPool.Close())
	trace := &d1EngineTrace{}
	pool := sql.OpenDB(d1EngineConnector{dsn: base.DB.Dialector.(*sqlite.Dialector).DSN, trace: trace})
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	root := base.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool = pool
	root.Statement.ConnPool = pool
	root.Statement.DB = root
	f := n1RealOnDB(t, true, root)
	r := d1EngineReceipt{Case: name}
	kind := types.NativeWikiNamespaceD1User
	table, column, id := "users", "avatar", "B"
	switch name {
	case "kb_text_nul":
		table, column, id = "knowledge_bases", "name", "public-kb"
		kind = types.NativeWikiNamespaceD1KnowledgeBase
	case "document_blob_invalid":
		table, column, id = "knowledges", "description", "public-doc"
		kind = types.NativeWikiNamespaceD1Document
	}
	if name != "small_full_namespace" {
		r.TargetTable, r.TargetColumn = table, column
		// Verify the real migrated schema before this test-only substitution.
		// Indexed email and trigger-encoded title failures remain old evidence;
		// no schema/index/trigger is removed to accommodate a large value.
		var modeledColumn int
		require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", table, column).Row().Scan(&modeledColumn))
		require.Equal(t, 1, modeledColumn)
		if table == "users" {
			var indexedAvatar int
			require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND tbl_name='users' AND lower(COALESCE(sql,'')) LIKE '%avatar%'").Row().Scan(&indexedAvatar))
			require.Zero(t, indexedAvatar)
		}
		if table == "knowledges" {
			var canonicalTrigger string
			require.NoError(t, f.db.Raw("SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='knowhub_knowledge_clock_update'").Row().Scan(&canonicalTrigger))
			require.Contains(t, canonicalTrigger, "json_array(NEW.title")
			require.NotContains(t, strings.ToLower(canonicalTrigger), "description")
		}
		// Populate before applying the engine cap; payload references do not
		// escape this block. Fixture size and storage type are checked in SQL.
		func() {
			var payload any
			if strings.Contains(name, "text") {
				payload = strings.Repeat("界\x00", d1EnginePayloadBytes/4)
			} else {
				payload = bytes.Repeat([]byte{0xff, 0, 0xfe, 0x80}, d1EnginePayloadBytes/4)
			}
			require.NoError(t, f.db.Exec("UPDATE "+table+" SET "+column+"=? WHERE id=?", payload, id).Error)
		}()
		require.NoError(t, f.db.Raw("SELECT octet_length("+column+"),typeof("+column+") FROM "+table+" WHERE id=?", id).Row().Scan(&r.PayloadBytes, &r.StorageClass))
		require.EqualValues(t, d1EnginePayloadBytes, r.PayloadBytes)
		if strings.Contains(name, "text") {
			require.Equal(t, "text", r.StorageClass)
		} else {
			require.Equal(t, "blob", r.StorageClass)
		}
	}
	var databaseList []struct{ Name, File string }
	require.NoError(t, f.db.Raw("PRAGMA database_list").Scan(&databaseList).Error)
	for _, row := range databaseList {
		if row.Name == "main" {
			info, e := os.Stat(row.File)
			require.NoError(t, e)
			r.FileBytes = info.Size()
		}
	}
	require.Positive(t, r.FileBytes)
	require.LessOrEqual(t, r.FileBytes, int64(d1EngineFileBytes))
	require.NoError(t, f.db.Exec("PRAGMA shrink_memory").Error)
	require.NoError(t, f.db.Exec("PRAGMA hard_heap_limit="+strconv.Itoa(d1EngineHeapBytes)).Error)
	require.NoError(t, f.db.Raw("PRAGMA hard_heap_limit").Row().Scan(&r.HeapBytes))
	require.EqualValues(t, d1EngineHeapBytes, r.HeapBytes)
	started := time.Now()
	trace.arm()
	h, readErr := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	// Emit bounded scalar diagnostics before the unchanged error assertion.
	// No cause string, SQL template, argument, credential or payload is logged.
	diagnostic := struct {
		Driver                 d1EngineTraceSnapshot
		Owner                  access.NativeD1EngineSnapshotForTest
		ReturnedSQLitePresent  bool
		ReturnedSQLiteCode     int
		ReturnedSQLiteExtended int
	}{Driver: trace.copy(), Owner: h.D1EngineSnapshotForTest()}
	var returnedNative sqlite3.Error
	if errors.As(readErr, &returnedNative) {
		diagnostic.ReturnedSQLitePresent = true
		diagnostic.ReturnedSQLiteCode = int(returnedNative.Code)
		diagnostic.ReturnedSQLiteExtended = int(returnedNative.ExtendedCode)
	}
	encodedDiagnostic, diagnosticErr := json.Marshal(diagnostic)
	if diagnosticErr == nil {
		fmt.Println("D1_ENGINE_DIAGNOSTIC:" + string(encodedDiagnostic))
	}
	require.NotNil(t, h)
	defer func() { _ = h.Abort(readErr) }()
	if name == "small_full_namespace" {
		require.NoError(t, readErr)
		require.Zero(t, h.OriginalObservedCount())
		require.NoError(t, h.Check())
		require.Zero(t, h.OriginalObservedCount())
		require.NoError(t, h.Complete())
		require.Equal(t, 1, h.OriginalObservedCount())
		require.Equal(t, uint8(3), h.D1Result().Lifetimes)
	} else {
		var budget *types.WikiMetadataReadBudgetError
		require.ErrorAs(t, readErr, &budget, "direct-column D1 header must budget-refuse, not SQLITE_NOMEM")
		require.Zero(t, h.OriginalObservedCount())
		require.Positive(t, h.D1Result().Headers[kind])
		require.Zero(t, h.D1Result().Materials[kind], "large outer value must not reach model hydration/material")
	}
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
	result := h.D1Result()
	r.Queries, r.DriverQueries, r.RegisteredRows = result.Queries, result.DriverQueries, result.RegisteredRows
	r.HeaderCount, r.MaterialCount = result.Headers[kind], result.Materials[kind]
	r.Lifetimes, r.Observed = result.Lifetimes, h.OriginalObservedCount()
	require.Equal(t, r.Queries, r.DriverQueries)
	require.Equal(t, r.DriverQueries, r.RegisteredRows)
	r.Elapsed = time.Since(started).String()
	require.Less(t, time.Since(started), 2*time.Second, "original product deadline remains unchanged")
	if name != "small_full_namespace" {
		// Comparison is confined to this bounded child, AFTER the genuine D1
		// refusal and owner release. It is not a replacement D1 header.
		var oldBytes int64
		oldErr := f.db.Raw("SELECT length(CAST("+column+" AS BLOB)) FROM "+table+" WHERE id=?", id).Row().Scan(&oldBytes)
		var sqliteErr sqlite3.Error
		require.True(t, errors.As(oldErr, &sqliteErr), "actual old CAST must return sqlite3.Error, got %T: %v", oldErr, oldErr)
		require.Equal(t, sqlite3.ErrNomem, sqliteErr.Code, "observed engine allocation failure, not fabricated OOM")
		r.OldSQLiteCode = int(sqliteErr.Code)
	}
	encoded, err := json.Marshal(r)
	require.NoError(t, err)
	fmt.Println(d1EngineMarker + string(encoded))
}
