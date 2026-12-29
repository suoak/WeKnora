package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const webWireBudget = 32768

type (
	webWireKey    struct{}
	webWireSample struct {
		count int
		time  time.Duration
	}
)

type webWireEvidence struct {
	mu      sync.Mutex
	labels  func(context.Context) []string
	samples map[string]webWireSample
	count   int
	dropped int
}

func (e *webWireEvidence) record(ctx context.Context, method, query string, elapsed time.Duration) {
	switch method {
	case "query", "row", "exec", "prepare", "begin", "commit", "rollback", "stmt_bind", "plan_query":
	default:
		return
	}
	kind, relation := webWireStatement(query)
	// A fixed query-shape label separates the keyword aggregate from other
	// canonical probes even when conservative tokenization rejects its long
	// policy expression. No SQL text or dynamic relation name is retained.
	if strings.HasPrefix(strings.TrimSpace(query), "WITH web_lexical AS MATERIALIZED (") {
		kind, relation = "select", "web_rank_keyword"
	}
	labels := []string{"unscoped"}
	if e.labels != nil {
		if current := e.labels(ctx); len(current) > 0 {
			labels = current
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.count >= webWireBudget {
		e.dropped++
		return
	}
	e.count++
	seen := map[string]bool{}
	for index, stage := range labels {
		if index >= 32 {
			break
		}
		if !webWireStage(stage) || seen[stage] {
			continue
		}
		seen[stage] = true
		key := stage + "/" + method + "/" + kind + "/" + relation
		value := e.samples[key]
		value.count++
		value.time += elapsed
		e.samples[key] = value
	}
}

func webWireStage(stage string) bool {
	switch stage {
	case "rank_indexed", "rank_dimension", "rank_keyword", "rank_vector",
		"unscoped", "search", "resolve", "rank", "rank_query", "rank_facts", "rank_document", "parsed_read",
		"body", "body_document", "body_presence", "engine_prepare", "keyword_retrieve", "vector_retrieve",
		"chunk_hydrate", "hit_dedupe", "final_validation", "hit_validation", "clocks", "clock_validation":
		return true
	default:
		return false
	}
}

func observeWebWire(ctx context.Context, method, query string, elapsed time.Duration) {
	if evidence, _ := ctx.Value(webWireKey{}).(*webWireEvidence); evidence != nil {
		evidence.record(ctx, method, query, elapsed)
	}
}

// Only call duration is observed. Rows.Next/Scan, QueryRow.Scan and prepared
// statement execution are deliberately not intercepted or included in opening time.
type webWireConn struct{ inner gorm.ConnPool }

func (p *webWireConn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if plan, _ := ctx.Value(webWirePlanKey{}).(*webWirePlan); plan != nil && webWireMainVector(query) {
		return nil, p.captureWebPlan(ctx, plan, query, args...)
	}
	started := time.Now()
	rows, err := p.inner.QueryContext(ctx, query, args...)
	observeWebWire(ctx, "query", query, time.Since(started))
	return rows, err
}

func (p *webWireConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	started := time.Now()
	row := p.inner.QueryRowContext(ctx, query, args...)
	observeWebWire(ctx, "row", query, time.Since(started))
	return row
}

func (p *webWireConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	started := time.Now()
	result, err := p.inner.ExecContext(ctx, query, args...)
	observeWebWire(ctx, "exec", query, time.Since(started))
	return result, err
}

func (p *webWireConn) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	started := time.Now()
	stmt, err := p.inner.PrepareContext(ctx, query)
	observeWebWire(ctx, "prepare", query, time.Since(started))
	return stmt, err
}

type webWireDB struct {
	*webWireConn
	db *sql.DB
}

func (p *webWireDB) GetDBConn() (*sql.DB, error) { return p.db, nil }
func (p *webWireDB) Ping() error                 { return p.db.Ping() }

func (p *webWireDB) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	started := time.Now()
	tx, err := p.db.BeginTx(ctx, options)
	observeWebWire(ctx, "begin", "", time.Since(started))
	if err != nil {
		return nil, err
	}
	return &webWireTx{webWireConn: &webWireConn{inner: tx}, tx: tx, db: p.db, ctx: ctx}, nil
}

type webWireTx struct {
	*webWireConn
	tx  *sql.Tx
	db  *sql.DB
	ctx context.Context
}

func (p *webWireTx) GetDBConn() (*sql.DB, error) { return p.db, nil }

func (p *webWireTx) Commit() error {
	started := time.Now()
	err := p.tx.Commit()
	observeWebWire(p.ctx, "commit", "", time.Since(started))
	return err
}

func (p *webWireTx) Rollback() error {
	started := time.Now()
	err := p.tx.Rollback()
	observeWebWire(p.ctx, "rollback", "", time.Since(started))
	return err
}

func (p *webWireTx) StmtContext(ctx context.Context, stmt *sql.Stmt) *sql.Stmt {
	started := time.Now()
	bound := p.tx.StmtContext(ctx, stmt)
	observeWebWire(ctx, "stmt_bind", "", time.Since(started))
	return bound
}

var (
	_ gorm.ConnPoolBeginner = (*webWireDB)(nil)
	_ gorm.GetDBConnector   = (*webWireDB)(nil)
	_ gorm.Tx               = (*webWireTx)(nil)
	_ gorm.GetDBConnector   = (*webWireTx)(nil)
)

// Install only on the original ordinary fixture pool before any grants exist.
// Enrolled native pools have exact-type proofs and must never be decorated here.
func installWebWirePool(t *testing.T, db *gorm.DB) {
	t.Helper()
	pool, ok := db.ConnPool.(*sql.DB)
	require.True(t, ok, "wire fixture requires the original ordinary sql.DB pool")
	require.Same(t, pool, db.Statement.ConnPool)
	wrapped := &webWireDB{webWireConn: &webWireConn{inner: pool}, db: pool}
	db.ConnPool = wrapped
	db.Statement.ConnPool = wrapped
}

func withWebWireEvidence(ctx context.Context, t *testing.T, db *gorm.DB,
	labels func(context.Context) []string,
) context.Context {
	t.Helper()
	if _, installed := db.ConnPool.(*webWireDB); !installed {
		return ctx
	}
	evidence := &webWireEvidence{labels: labels, samples: map[string]webWireSample{}}
	t.Cleanup(func() {
		evidence.mu.Lock()
		defer evidence.mu.Unlock()
		keys := make([]string, 0, len(evidence.samples))
		for key := range evidence.samples {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			value := evidence.samples[key]
			t.Logf("synthetic driver inclusive stage/method/kind/outer_relation=%s calls=%d open_exec_duration=%s",
				key, value.count, value.time)
		}
		t.Logf("synthetic driver observations=%d dropped=%d", evidence.count, evidence.dropped)
		require.Positive(t, evidence.count, "the opt-in request must reach the real pool")
	})
	return context.WithValue(ctx, webWireKey{}, evidence)
}

// Lex only enough SQL structure to identify an outer verb and relation. Literal
// values/comments and nested subqueries cannot supply a relation category.
func webWireStatement(query string) (string, string) {
	kind := "other"
	depth := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '\'' || c == '"':
			quote := c
			i++
			for i < len(query) {
				if query[i] == '\\' && quote == '\'' && i+1 < len(query) {
					return "other", "other" // Standard and escape-string modes differ here.
				} else if query[i] == quote {
					i++
					if i < len(query) && query[i] == quote {
						i++
					} else {
						break
					}
				} else {
					i++
				}
			}
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			for i < len(query) && query[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			// Conservatively classify comments with nested delimiters as unknown.
			end := strings.Index(query[i+2:], "*/")
			if end < 0 || strings.Contains(query[i+2:i+2+end], "/*") {
				return "other", "other"
			}
			i += end + 4
		case c == '$':
			end := i + 1
			for end < len(query) && (query[end] == '_' || query[end] >= 'a' && query[end] <= 'z' ||
				query[end] >= 'A' && query[end] <= 'Z' || query[end] >= '0' && query[end] <= '9') {
				end++
			}
			if end < len(query) && query[end] == '$' {
				tag := query[i : end+1]
				closeAt := strings.Index(query[end+1:], tag)
				if closeAt < 0 {
					return "other", "other"
				}
				i = end + 1 + closeAt + len(tag)
			} else {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			depth--
			if depth < 0 {
				return "other", "other"
			}
			i++
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_':
			start := i
			for i < len(query) && (query[i] >= 'a' && query[i] <= 'z' || query[i] >= 'A' && query[i] <= 'Z' ||
				query[i] == '_' || query[i] >= '0' && query[i] <= '9') {
				i++
			}
			if depth != 0 {
				continue
			}
			word := strings.ToLower(query[start:i])
			if kind == "other" {
				switch word {
				case "select", "insert", "update", "delete":
					kind = word
					if kind == "update" {
						return kind, webWireOuterRelation(query[i:])
					}
				}
			} else if word == "from" && kind != "insert" || word == "into" && kind == "insert" {
				return kind, webWireOuterRelation(query[i:])
			}
		default:
			i++
		}
	}
	if kind == "select" {
		return kind, "scalar"
	}
	return kind, "other"
}

func webWireOuterRelation(rest string) string {
	rest = strings.TrimSpace(rest)
	if strings.HasPrefix(rest, "(") {
		return "derived"
	}
	var name string
	for {
		if rest == "" {
			return "other"
		}
		end := 0
		if rest[0] == '"' {
			end = strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return "other"
			}
			name, rest = rest[1:end+1], rest[end+2:]
		} else {
			for end < len(rest) && (rest[end] >= 'a' && rest[end] <= 'z' || rest[end] >= 'A' && rest[end] <= 'Z' ||
				rest[end] >= '0' && rest[end] <= '9' || rest[end] == '_') {
				end++
			}
			if end == 0 {
				return "other"
			}
			name, rest = rest[:end], rest[end:]
		}
		rest = strings.TrimSpace(rest)
		if strings.HasPrefix(rest, ".") {
			rest = strings.TrimSpace(rest[1:])
			continue
		}
		break
	}
	return webWireRelationName(name)
}

func webWireRelationName(name string) string {
	switch strings.ToLower(name) {
	case "tenants":
		return "tenant"
	case "users":
		return "account"
	case "tenant_members":
		return "membership"
	case "knowledge_bases", "feishu_private_kbs", "tenant_portal_configs":
		return "kb"
	case "kb_shares", "organizations", "organization_tenant_members":
		return "share"
	case "knowledges":
		return "doc"
	case "knowledge_access_policies", "kb_publication_policies", "enterprise_space_policies":
		return "policy"
	case "document_access_epochs":
		return "epoch"
	case "document_subject_grants":
		return "subject"
	case "chunks":
		return "chunk"
	case "embeddings":
		return "embedding"
	default:
		return "other"
	}
}

type webWirePlanKey struct{}

var (
	errWebWirePlanDone   = errors.New("web test plan capture complete")
	errWebWirePlanFailed = errors.New("web test plan capture failed")
	errWebWirePlanReplay = errors.New("web test plan capture already attempted")
)

type webWirePlan struct {
	used      atomic.Bool
	captured  atomic.Bool
	nodes     []webWirePlanNode
	truncated bool
	summary   webWirePlanSummary
}

type webWirePlanNode struct {
	Depth                                         int
	Kind, Relation                                string
	PlannedRows, ActualRows, Loops                float64
	Startup, Total                                float64
	SharedHit, SharedRead, SharedDirty, SharedOut int64
	TempRead, TempOut                             int64
}

type webWirePlanSummary struct {
	Planning, Execution                                    float64
	JITFunctions                                           int64
	Generation, Inlining, Optimization, Emission, JITTotal float64
}

// This marker is test-only and conveys no authority. It recognizes only the
// already-admitted main non-bulk vector query, never a preflight or denied query.
func webWireMainVector(query string) bool {
	query = strings.TrimSpace(query)
	if !strings.Contains(query, "<=>") {
		return false
	}
	return strings.HasPrefix(query, "WITH authorized AS MATERIALIZED (") &&
		strings.Contains(query, "FROM authorized WHERE") && strings.Contains(query, "embedding::halfvec(") ||
		strings.HasPrefix(query, "WITH portal_vector_candidates AS MATERIALIZED (") &&
			strings.Contains(query, "FROM portal_vector_candidates") &&
			strings.Contains(query, "SELECT proof.id,proof.content")
}

func TestWebWirePlanRecognizesNativeVectorShapesOnly(t *testing.T) {
	for _, query := range []string{
		"WITH authorized AS MATERIALIZED (SELECT embedding::halfvec(3) FROM embeddings) " +
			"SELECT * FROM authorized WHERE embedding::halfvec(3) <=> $1::halfvec(3) <= $2",
		"WITH portal_vector_candidates AS MATERIALIZED (SELECT embedding <=> $1 AS distance FROM embeddings) " +
			"SELECT proof.id,proof.content FROM portal_vector_candidates JOIN LATERAL (SELECT 1) proof ON true",
	} {
		require.True(t, webWireMainVector(query))
	}
	for _, query := range []string{
		"SELECT EXISTS (SELECT 1 FROM embeddings)",
		"SELECT 1 FROM portal_vector_candidates",
		"WITH authorized AS MATERIALIZED (SELECT 1) SELECT * FROM authorized WHERE true",
	} {
		require.False(t, webWireMainVector(query))
	}
}

func (p *webWireConn) captureWebPlan(ctx context.Context, plan *webWirePlan, query string, args ...any) error {
	if !plan.used.CompareAndSwap(false, true) {
		return errWebWirePlanReplay
	}
	started := time.Now()
	rows, err := p.inner.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...)
	observeWebWire(ctx, "plan_query", query, time.Since(started))
	if err != nil {
		return errWebWirePlanFailed
	}
	defer func() { _ = rows.Close() }()
	var encoded []byte
	if !rows.Next() || rows.Scan(&encoded) != nil || len(encoded) > 8*1024*1024 {
		return errWebWirePlanFailed
	}
	if rows.Next() || rows.Err() != nil || rows.Close() != nil {
		return errWebWirePlanFailed
	}
	if !decodeWebWirePlan(encoded, plan) {
		return errWebWirePlanFailed
	}
	plan.captured.Store(true)
	return errWebWirePlanDone
}

// Only these numeric fields and sanitized fixed labels survive JSON decoding.
// Predicates, Output, aliases, index names, SQL and other plan text are discarded.
func decodeWebWirePlan(encoded []byte, plan *webWirePlan) bool {
	type rawNode struct {
		Kind     string    `json:"Node Type"`
		Relation string    `json:"Relation Name"`
		Planned  float64   `json:"Plan Rows"`
		Actual   float64   `json:"Actual Rows"`
		Loops    float64   `json:"Actual Loops"`
		Startup  float64   `json:"Actual Startup Time"`
		Total    float64   `json:"Actual Total Time"`
		Hit      int64     `json:"Shared Hit Blocks"`
		Read     int64     `json:"Shared Read Blocks"`
		Dirty    int64     `json:"Shared Dirtied Blocks"`
		Out      int64     `json:"Shared Written Blocks"`
		TempRead int64     `json:"Temp Read Blocks"`
		TempOut  int64     `json:"Temp Written Blocks"`
		Children []rawNode `json:"Plans"`
	}
	var documents []struct {
		Plan      *rawNode `json:"Plan"`
		Planning  float64  `json:"Planning Time"`
		Execution float64  `json:"Execution Time"`
		JIT       struct {
			Functions int64 `json:"Functions"`
			Timing    struct {
				Generation   float64 `json:"Generation"`
				Inlining     float64 `json:"Inlining"`
				Optimization float64 `json:"Optimization"`
				Emission     float64 `json:"Emission"`
				Total        float64 `json:"Total"`
			} `json:"Timing"`
		} `json:"JIT"`
	}
	if json.Unmarshal(encoded, &documents) != nil || len(documents) != 1 || documents[0].Plan == nil {
		return false
	}
	var walk func(rawNode, int)
	walk = func(node rawNode, depth int) {
		if depth > 32 || len(plan.nodes) >= 128 {
			plan.truncated = true
			return
		}
		plan.nodes = append(plan.nodes, webWirePlanNode{
			Depth: depth, Kind: webWirePlanKind(node.Kind), Relation: webWireRelationName(node.Relation),
			PlannedRows: node.Planned, ActualRows: node.Actual, Loops: node.Loops,
			Startup: node.Startup, Total: node.Total,
			SharedHit: node.Hit, SharedRead: node.Read, SharedDirty: node.Dirty, SharedOut: node.Out,
			TempRead: node.TempRead, TempOut: node.TempOut,
		})
		for _, child := range node.Children {
			walk(child, depth+1)
		}
	}
	document := documents[0]
	walk(*document.Plan, 0)
	plan.summary = webWirePlanSummary{
		Planning: document.Planning, Execution: document.Execution, JITFunctions: document.JIT.Functions,
		Generation: document.JIT.Timing.Generation, Inlining: document.JIT.Timing.Inlining,
		Optimization: document.JIT.Timing.Optimization, Emission: document.JIT.Timing.Emission,
		JITTotal: document.JIT.Timing.Total,
	}
	return len(plan.nodes) > 0
}

func webWirePlanKind(kind string) string {
	switch kind {
	case "Aggregate", "CTE Scan", "Seq Scan", "Index Scan", "Index Only Scan", "Bitmap Heap Scan", "Bitmap Index Scan",
		"Nested Loop", "Hash Join", "Merge Join", "Sort", "Limit", "Result", "Subquery Scan", "Gather", "Gather Merge",
		"Materialize", "Memoize", "Hash", "Append", "Incremental Sort", "WindowAgg", "Group", "Unique", "SetOp",
		"Recursive Union", "WorkTable Scan", "Function Scan", "Values Scan",
		"Foreign Scan", "Custom Scan", "ProjectSet":
		return kind
	default:
		return "other"
	}
}

func TestWebWirePlanIsSingleReplacementAndDropsPrivatePlanFields(t *testing.T) {
	pool, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	wrapped := &webWireConn{inner: pool}
	query := "WITH authorized AS MATERIALIZED (SELECT embedding::halfvec(3) FROM embeddings) " +
		"SELECT * FROM authorized WHERE embedding::halfvec(3) <=> $1::halfvec(3) <= $2"
	planJSON := `[{"Plan":{"Node Type":"Nested Loop","Relation Name":"private_relation",
"Filter":"private SQL predicate and body","Output":["private locator"],"Actual Rows":2,"Actual Loops":1,
"Plan Rows":4,"Actual Total Time":12.5,"Plans":[{"Node Type":"private kind","Relation Name":"chunks",
"Actual Rows":201,"Actual Loops":2,"Shared Hit Blocks":17,"Index Name":"private index"}]},
"Query":"private original SQL","Planning Time":1.5,"Execution Time":13,
"JIT":{"Functions":4,"Timing":{"Generation":2,"Inlining":3,"Optimization":4,"Emission":5,"Total":14}}}]`
	plan := &webWirePlan{}
	ctx := context.WithValue(context.Background(), webWirePlanKey{}, plan)
	// Without the marker, the same main statement remains entirely unchanged.
	mock.ExpectQuery(query).WithArgs("private vector", 0.4).
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1)).RowsWillBeClosed()
	rows, err := wrapped.QueryContext(context.Background(), query, "private vector", 0.4)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	// Preflights are not eligible for replacement even with the marker.
	mock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1)).RowsWillBeClosed()
	rows, err = wrapped.QueryContext(ctx, "SELECT 1")
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	require.False(t, plan.used.Load())
	mock.ExpectQuery("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query).WithArgs("private vector", 0.4).
		WillReturnRows(sqlmock.NewRows([]string{"QUERY PLAN"}).AddRow(planJSON)).RowsWillBeClosed()
	rows, err = wrapped.QueryContext(ctx, query, "private vector", 0.4)
	require.Nil(t, rows)
	require.ErrorIs(t, err, errWebWirePlanDone)
	require.True(t, plan.captured.Load())
	require.Len(t, plan.nodes, 2)
	require.Equal(t, "other", plan.nodes[0].Relation)
	require.Equal(t, "other", plan.nodes[1].Kind)
	require.Equal(t, "chunk", plan.nodes[1].Relation)
	require.Equal(t, float64(201), plan.nodes[1].ActualRows)
	require.Equal(t, float64(14), plan.summary.JITTotal)
	encoded, err := json.Marshal(struct {
		Nodes   []webWirePlanNode
		Summary webWirePlanSummary
	}{plan.nodes, plan.summary})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "private")
	_, err = wrapped.QueryContext(ctx, query, "private vector", 0.4)
	require.ErrorIs(t, err, errWebWirePlanReplay)
	require.NoError(t, mock.ExpectationsWereMet(), "neither the original SELECT nor EXPLAIN may be replayed")
}

func TestWebWirePlanTreeIsBounded(t *testing.T) {
	children := make([]map[string]any, 200)
	for i := range children {
		children[i] = map[string]any{"Node Type": "Seq Scan", "Relation Name": "embeddings"}
	}
	encoded, err := json.Marshal([]any{map[string]any{
		"Plan": map[string]any{"Node Type": "Append", "Plans": children},
	}})
	require.NoError(t, err)
	plan := &webWirePlan{}
	require.True(t, decodeWebWirePlan(encoded, plan))
	require.True(t, plan.truncated)
	require.Len(t, plan.nodes, 128)
}

type webWireFake struct {
	t     *testing.T
	ctx   context.Context
	query string
	args  []any
	err   error
	row   *sql.Row
	calls int
}

func (p *webWireFake) check(ctx context.Context, query string, args []any) {
	p.calls++
	require.Same(p.t, p.ctx, ctx)
	require.Equal(p.t, p.query, query)
	require.Equal(p.t, p.args, args)
	if len(args) > 0 {
		require.Same(p.t, &p.args[0], &args[0], "forward the original variadic slice")
	}
}

func (p *webWireFake) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.check(ctx, query, args)
	return nil, p.err
}

func (p *webWireFake) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p.check(ctx, query, args)
	return nil, p.err
}

func (p *webWireFake) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.check(ctx, query, args)
	return p.row
}

func (p *webWireFake) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	p.check(ctx, query, nil)
	return nil, p.err
}

func TestWebWireForwardsExactlyOnceWithoutErrorOrDataObservation(t *testing.T) {
	evidence := &webWireEvidence{samples: map[string]webWireSample{}}
	ctx := context.WithValue(context.Background(), webWireKey{}, evidence)
	sentinel := errors.New("private error text")
	fake := &webWireFake{
		t: t, ctx: ctx, query: "SELECT 'private body' FROM chunks WHERE id=?", args: []any{"private ID"},
		err: sentinel, row: &sql.Row{},
	}
	wrapped := &webWireConn{inner: fake}
	_, err := wrapped.QueryContext(ctx, fake.query, fake.args...)
	require.Same(t, sentinel, err)
	_, err = wrapped.ExecContext(ctx, fake.query, fake.args...)
	require.Same(t, sentinel, err)
	require.Same(t, fake.row, wrapped.QueryRowContext(ctx, fake.query, fake.args...))
	fake.args = nil
	_, err = wrapped.PrepareContext(ctx, fake.query)
	require.Same(t, sentinel, err)
	require.Equal(t, 4, fake.calls)
	require.Equal(t, 4, evidence.count)
	for key := range evidence.samples {
		require.NotContains(t, key, "private")
		require.True(t, strings.HasSuffix(key, "/select/chunk"))
	}
}

func TestWebWireOuterRelationAndPrivacy(t *testing.T) {
	for _, tc := range []struct{ query, kind, relation string }{
		{"SELECT (SELECT count(*) FROM chunks) FROM embeddings", "select", "embedding"},
		{"WITH hidden AS (SELECT * FROM chunks) SELECT * FROM embeddings", "select", "embedding"},
		{"SELECT EXISTS(SELECT 1 FROM chunks)", "select", "scalar"},
		{"SELECT * FROM (SELECT * FROM chunks) q", "select", "derived"},
		{"SELECT 'FROM chunks' FROM arbitrary_private_table", "select", "other"},
		{"SELECT $$FROM chunks$$ FROM embeddings", "select", "embedding"},
		{"SELECT $tag$FROM chunks$tag$ FROM embeddings", "select", "embedding"},
		{"SELECT $tag2$FROM chunks$tag2$ FROM embeddings", "select", "embedding"},
		{"/* FROM chunks */ SELECT * FROM \"schema\".\"embeddings\"", "select", "embedding"},
		{"UPDATE knowledges SET title='FROM chunks'", "update", "doc"},
		{"INSERT INTO embeddings(content) VALUES('private')", "insert", "embedding"},
		{"DELETE FROM chunks WHERE id='private'", "delete", "chunk"},
	} {
		kind, relation := webWireStatement(tc.query)
		require.Equal(t, tc.kind, kind)
		require.Equal(t, tc.relation, relation)
	}
	evidence := &webWireEvidence{samples: map[string]webWireSample{}, labels: func(context.Context) []string {
		return []string{"private stage", "body", "body"}
	}}
	for range webWireBudget + 10 {
		evidence.record(context.Background(), "query", "SELECT 'private body' FROM embeddings", time.Nanosecond)
	}
	require.Equal(t, webWireBudget, evidence.count)
	require.Equal(t, 10, evidence.dropped)
	require.Len(t, evidence.samples, 1)
	require.Equal(t, webWireBudget, evidence.samples["body/query/select/embedding"].count)
}

func TestWebWireConcurrentCounters(t *testing.T) {
	evidence := &webWireEvidence{samples: map[string]webWireSample{}, labels: func(context.Context) []string {
		return []string{"body", "search"}
	}}
	var workers sync.WaitGroup
	for range 32 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 32 {
				evidence.record(context.Background(), "query", "SELECT * FROM embeddings", time.Nanosecond)
			}
		}()
	}
	workers.Wait()
	require.Equal(t, 1024, evidence.count)
	require.Equal(t, webWireSample{count: 1024, time: 1024 * time.Nanosecond},
		evidence.samples["body/query/select/embedding"])
	require.Equal(t, evidence.samples["body/query/select/embedding"], evidence.samples["search/query/select/embedding"])
}

func TestWebWireSQLiteTransactionsAndNamespaceIdentity(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec("CREATE TABLE evidence(value INTEGER)").Error)
	config := db.Config
	installWebWirePool(t, db)
	require.Same(t, config, db.Config)
	require.Same(t, db.ConnPool, db.Statement.ConnPool)
	evidence := &webWireEvidence{samples: map[string]webWireSample{}}
	ctx := context.WithValue(context.Background(), webWireKey{}, evidence)
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		actualDB, err := tx.DB()
		require.NoError(t, err)
		require.Same(t, pool, actualDB)
		require.NoError(t, tx.Exec("INSERT INTO evidence VALUES(?)", 1).Error)
		stmt, err := tx.Statement.ConnPool.PrepareContext(ctx, "INSERT INTO evidence VALUES(?)")
		require.NoError(t, err)
		defer func() { require.NoError(t, stmt.Close()) }()
		bound := tx.Statement.ConnPool.(gorm.Tx).StmtContext(ctx, stmt)
		_, err = bound.ExecContext(ctx, 2)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.NoError(t, err)
	sentinel := errors.New("rollback requested")
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("INSERT INTO evidence VALUES(?)", 3).Error)
		return sentinel
	})
	require.Same(t, sentinel, err)
	var count int
	rows, err := db.Statement.ConnPool.QueryContext(ctx, "SELECT value FROM evidence ORDER BY value")
	require.NoError(t, err)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, rows.Close())
	require.NoError(t, db.Statement.ConnPool.QueryRowContext(ctx, "SELECT count(*) FROM evidence").Scan(&count))
	require.Equal(t, 2, count)
	require.ErrorIs(t, db.Statement.ConnPool.QueryRowContext(ctx, "SELECT value FROM evidence WHERE value=9").
		Scan(&count), sql.ErrNoRows)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = db.Statement.ConnPool.QueryContext(canceled, "SELECT value FROM evidence")
	require.ErrorIs(t, err, context.Canceled)
	for _, method := range []string{"begin", "commit", "rollback", "prepare", "stmt_bind", "row", "query", "exec"} {
		found := false
		for key := range evidence.samples {
			found = found || strings.HasPrefix(key, "unscoped/"+method+"/")
		}
		require.True(t, found, "missing forwarded method %s", method)
	}
}

func TestWebWireTransactionErrorsAreNotReplayed(t *testing.T) {
	pool, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	wrapped := &webWireDB{webWireConn: &webWireConn{inner: pool}, db: pool}
	ctx := context.Background()
	sentinel := errors.New("private transaction failure")
	mock.ExpectBegin().WillReturnError(sentinel)
	_, err = wrapped.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.Same(t, sentinel, err)
	mock.ExpectBegin()
	mock.ExpectCommit().WillReturnError(sentinel)
	transaction, err := wrapped.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.Same(t, sentinel, transaction.(gorm.TxCommitter).Commit())
	mock.ExpectBegin()
	mock.ExpectRollback().WillReturnError(sentinel)
	transaction, err = wrapped.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.Same(t, sentinel, transaction.(gorm.TxCommitter).Rollback())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWebWireRankKeywordLabelRetainsNoSQLOrValues(t *testing.T) {
	evidence := &webWireEvidence{samples: map[string]webWireSample{}}
	query := "WITH web_lexical AS MATERIALIZED (SELECT private_body FROM private_table) " +
		"SELECT private_subject"
	evidence.record(context.Background(), "query", query, time.Millisecond)
	require.Equal(t, 1, evidence.count)
	require.Len(t, evidence.samples, 1)
	for label, sample := range evidence.samples {
		require.Equal(t, "unscoped/query/select/web_rank_keyword", label)
		require.NotContains(t, label, "private")
		require.Equal(t, 1, sample.count)
	}
}
