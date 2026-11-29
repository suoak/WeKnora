package router

import (
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

func controlledSQLCategory(sql string) string {
	lower := strings.ToLower(sql)
	if strings.Contains(lower, "update") && strings.Contains(lower, "tenant_api_keys") &&
		strings.Contains(lower, "last_used_at") {
		return "key_last_used_maintenance"
	}
	if strings.Contains(lower, "paradedb.score(") && strings.Contains(lower, "|||") {
		return "bm25"
	}
	if strings.Contains(lower, "<=>") {
		return "vector"
	}
	return "other"
}

// These are client-driver inclusive wall times, not server CPU or wire RTT.
// Only actual QueryEnd hooks contribute duration; transaction-return recovery
// retains its original count/ack meaning but is not a synthetic QueryEnd sample.
type controlledDriverObservation struct {
	TraceEnds                         int64 `json:"trace_ends"`
	DurationNanos                     int64 `json:"duration_nanos"`
	MaxDurationNanos                  int64 `json:"max_duration_nanos"`
	TransactionReturnsWithoutTraceEnd int64 `json:"transaction_returns_without_trace_end"`
	Errors                            int64 `json:"errors"`
	CanceledErrors                    int64 `json:"canceled_errors"`
	DeadlineErrors                    int64 `json:"deadline_errors"`
	ServerQueryCanceledErrors         int64 `json:"server_query_canceled_errors"`
	SelectRowAckCalls                 int64 `json:"select_row_ack_calls"`
	SelectRows                        int64 `json:"select_rows"`
	OtherRowAckCalls                  int64 `json:"other_row_ack_calls"`
	OtherRows                         int64 `json:"other_rows"`
	RowsUnknownCalls                  int64 `json:"rows_unknown_calls"`
}

// A non-row command's RowsAffected()=0 is not evidence of a known zero.
// Recognize only bounded numeric row-count tags; never retain the raw tag.
func controlledCommandRows(tag pgconn.CommandTag) (int64, bool, bool) {
	parts := strings.Fields(tag.String())
	if len(parts) < 2 {
		return 0, false, false
	}
	selectRows := false
	switch parts[0] {
	case "SELECT":
		selectRows = true
	case "UPDATE", "DELETE", "MERGE", "COPY", "FETCH", "MOVE":
	case "INSERT":
		if len(parts) != 3 {
			return 0, false, false
		}
		if _, err := strconv.ParseUint(parts[1], 10, 32); err != nil {
			return 0, false, false
		}
	default:
		return 0, false, false
	}
	if parts[0] != "INSERT" && len(parts) != 2 {
		return 0, false, false
	}
	token := parts[len(parts)-1]
	for _, digit := range token {
		if digit < '0' || digit > '9' {
			return 0, false, false
		}
	}
	rows, err := strconv.ParseUint(token, 10, 63)
	if err != nil {
		return 0, false, false
	}
	return int64(rows), selectRows, true
}

func (o *controlledDriverObservation) record(started, ended time.Time, actualEnd bool, data pgx.TraceQueryEndData) {
	if actualEnd {
		o.TraceEnds++
		duration := int64(ended.Sub(started))
		o.DurationNanos += duration
		o.MaxDurationNanos = max(o.MaxDurationNanos, duration)
	} else {
		o.TransactionReturnsWithoutTraceEnd++
	}
	if data.Err != nil {
		o.Errors++
	}
	if errors.Is(data.Err, context.Canceled) {
		o.CanceledErrors++
	}
	if errors.Is(data.Err, context.DeadlineExceeded) {
		o.DeadlineErrors++
	}
	var serverError *pgconn.PgError
	if errors.As(data.Err, &serverError) && serverError.Code == "57014" {
		o.ServerQueryCanceledErrors++
	}
	rows, selected, known := controlledCommandRows(data.CommandTag)
	switch {
	case !known:
		o.RowsUnknownCalls++
	case selected:
		o.SelectRowAckCalls++
		o.SelectRows += rows
	default:
		o.OtherRowAckCalls++
		o.OtherRows += rows
	}
}

type controlledDriverCategory struct {
	Observation              controlledDriverObservation `json:"observation"`
	Calls                    int                         `json:"calls"`
	ServerCommandCompletions int                         `json:"server_command_completions"`
	ServerErrorResponses     int                         `json:"server_error_responses"`
	UnconfirmedCancellations int                         `json:"unconfirmed_cancellations"`
	UnconfirmedClientErrors  int                         `json:"unconfirmed_client_errors"`
	NoCommandTagNoError      int                         `json:"no_command_tag_no_error"`
}

type controlledDriverSnapshot struct {
	Categories                       map[string]controlledDriverCategory  `json:"categories"`
	InFlight                         int                                  `json:"in_flight"`
	InvalidEnd                       int                                  `json:"invalid_end_events"`
	Outstanding                      []controlledDriverOutstanding        `json:"outstanding"`
	Statements                       map[string]controlledDriverStatement `json:"statements"`
	TransactionReturnReconciliations int                                  `json:"transaction_return_reconciliations"`
	StackCaptures                    int                                  `json:"stack_captures"`
	StackMode                        string                               `json:"stack_mode"`
}

type controlledDriverStatement struct {
	Category string                   `json:"category"`
	Callers  []string                 `json:"callers"`
	Counts   controlledDriverCategory `json:"counts"`
}

type controlledDriverOutstanding struct {
	Category        string   `json:"category"`
	StatementSHA256 string   `json:"statement_sha256"`
	Callers         []string `json:"callers"`
}

type controlledDriverSQLCounts struct {
	mu                               sync.Mutex
	categories                       map[string]controlledDriverCategory
	inFlight                         int
	invalidEnd                       int
	active                           map[*controlledDriverSpan]bool
	statements                       map[string]controlledDriverStatement
	transactionReturnReconciliations int
	stackCaptures                    int
	stackMode                        string
}

type (
	controlledDriverSpan struct {
		category           string
		startedAt          time.Time
		statementSHA256    string
		callers            []string
		conn               *pgx.Conn
		transactionCommand string
	}
	controlledDriverSpanKey struct{}
)

// This observes pgx calls without changing query text, parameters, transport,
// server logging, permissions or deadlines. It never retains SQL or arguments.
func (c *controlledDriverSQLCounts) TraceQueryStart(
	ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData,
) context.Context {
	startedAt := time.Now()
	category := controlledSQLCategory(data.SQL)
	digest := sha256.Sum256([]byte(data.SQL))
	span := &controlledDriverSpan{category: category, statementSHA256: hex.EncodeToString(digest[:])}
	span.startedAt = startedAt
	span.conn = conn
	if data.SQL == "rollback" || data.SQL == "commit" {
		span.transactionCommand = data.SQL
	}
	c.mu.Lock()
	if c.categories == nil {
		c.categories = make(map[string]controlledDriverCategory)
	}
	if c.active == nil {
		c.active = make(map[*controlledDriverSpan]bool)
	}
	c.active[span] = true
	if c.statements == nil {
		c.statements = make(map[string]controlledDriverStatement)
	}
	statement := c.statements[span.statementSHA256]
	// The historical probe sampled48 stack frames on every SQL invocation,
	// although only the first stack per fingerprint was retained. Keep that
	// behavior explicit for overhead experiments, never as the new default.
	if c.stackMode == "legacy_each" || (c.stackMode != "none" && statement.Counts.Calls == 0) {
		var pcs [48]uintptr
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
		for {
			frame, more := frames.Next()
			if strings.HasPrefix(frame.Function, "github.com/Tencent/WeKnora/") {
				span.callers = append(span.callers, frame.Function)
			}
			if !more {
				break
			}
		}
		c.stackCaptures++
	} else {
		span.callers = statement.Callers
	}
	statement.Category = category
	if statement.Callers == nil {
		statement.Callers = append([]string(nil), span.callers...)
	}
	statement.Counts.Calls++
	c.statements[span.statementSHA256] = statement
	entry := c.categories[category]
	entry.Calls++
	c.categories[category] = entry
	c.inFlight++
	c.mu.Unlock()
	return context.WithValue(ctx, controlledDriverSpanKey{}, span)
}

func (c *controlledDriverSQLCounts) TraceQueryEnd(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData,
) {
	// Capture before acquiring the observer mutex; lock contention after the
	// actual hook boundary must not lengthen this query's recorded duration.
	c.finishQuery(ctx, data, time.Now(), true)
}

func (c *controlledDriverSQLCounts) finishQuery(
	ctx context.Context, data pgx.TraceQueryEndData, ended time.Time, actualEnd bool,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	span, ok := ctx.Value(controlledDriverSpanKey{}).(*controlledDriverSpan)
	if !ok || !c.active[span] || c.inFlight == 0 {
		c.invalidEnd++
		return
	}
	delete(c.active, span)
	c.inFlight--
	entry := c.categories[span.category]
	statement := c.statements[span.statementSHA256]
	entry.Observation.record(span.startedAt, ended, actualEnd, data)
	statement.Counts.Observation.record(span.startedAt, ended, actualEnd, data)
	var serverError *pgconn.PgError
	switch {
	case data.CommandTag.String() != "":
		entry.ServerCommandCompletions++
		statement.Counts.ServerCommandCompletions++
	case errors.As(data.Err, &serverError):
		entry.ServerErrorResponses++
		statement.Counts.ServerErrorResponses++
	case errors.Is(data.Err, context.Canceled), errors.Is(data.Err, context.DeadlineExceeded):
		entry.UnconfirmedCancellations++
		statement.Counts.UnconfirmedCancellations++
	case data.Err != nil:
		entry.UnconfirmedClientErrors++
		statement.Counts.UnconfirmedClientErrors++
	default:
		entry.NoCommandTagNoError++
		statement.Counts.NoCommandTagNoError++
	}
	c.categories[span.category] = entry
	c.statements[span.statementSHA256] = statement
}

func (c *controlledDriverSQLCounts) reset() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight != 0 {
		return false
	}
	c.categories = make(map[string]controlledDriverCategory)
	c.active = make(map[*controlledDriverSpan]bool)
	c.statements = make(map[string]controlledDriverStatement)
	c.invalidEnd = 0
	c.transactionReturnReconciliations = 0
	c.stackCaptures = 0
	return true
}

func (c *controlledDriverSQLCounts) snapshot() controlledDriverSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := controlledDriverSnapshot{
		Categories: make(map[string]controlledDriverCategory), InFlight: c.inFlight, InvalidEnd: c.invalidEnd,
		Statements:                       make(map[string]controlledDriverStatement),
		TransactionReturnReconciliations: c.transactionReturnReconciliations,
		StackCaptures:                    c.stackCaptures,
		StackMode:                        c.stackMode,
	}
	if result.StackMode == "" {
		result.StackMode = "first"
	}
	for category, value := range c.categories {
		result.Categories[category] = value
	}
	for span := range c.active {
		result.Outstanding = append(result.Outstanding, controlledDriverOutstanding{
			Category: span.category, StatementSHA256: span.statementSHA256,
			Callers: append([]string(nil), span.callers...),
		})
	}
	for digest, statement := range c.statements {
		statement.Callers = append([]string(nil), statement.Callers...)
		result.Statements[digest] = statement
	}
	return result
}

// pgx v5.9.2 Conn.Exec returns before TraceQueryEnd when deallocating an
// invalidated cached statement fails. Rollback after query cancellation reaches
// that path. Observe the actual stdlib transaction return instead of fabricating
// a CommandComplete or treating the missing trace event as an active SQL query.
func (c *controlledDriverSQLCounts) transactionReturned(conn *pgx.Conn, command string, err error) {
	c.mu.Lock()
	var pending *controlledDriverSpan
	for span := range c.active {
		if span.conn == conn && span.transactionCommand == command {
			if pending != nil {
				c.invalidEnd++
				c.mu.Unlock()
				return
			}
			pending = span
		}
	}
	if pending != nil {
		c.transactionReturnReconciliations++
	}
	c.mu.Unlock()
	if pending != nil {
		ctx := context.WithValue(context.Background(), controlledDriverSpanKey{}, pending)
		c.finishQuery(ctx, pgx.TraceQueryEndData{Err: err}, time.Time{}, false)
	}
}

type controlledSQLConnector struct {
	driver.Connector
	counts *controlledDriverSQLCounts
}

func (c controlledSQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	pgxConn, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("unexpected controlled driver connection type")
	}
	return &controlledSQLConn{Conn: pgxConn, counts: c.counts}, nil
}

// Embedding the exact stdlib.Conn preserves all its optional driver interfaces
// and implementations. Only transaction result observation is added.
type controlledSQLConn struct {
	*stdlib.Conn
	counts *controlledDriverSQLCounts
}

func (c *controlledSQLConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return controlledSQLTx{Tx: tx, conn: c.Conn.Conn(), counts: c.counts}, nil
}

func (c *controlledSQLConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

type controlledSQLTx struct {
	driver.Tx
	conn   *pgx.Conn
	counts *controlledDriverSQLCounts
}

func (tx controlledSQLTx) Rollback() error {
	err := tx.Tx.Rollback()
	tx.counts.transactionReturned(tx.conn, "rollback", err)
	return err
}

func (tx controlledSQLTx) Commit() error {
	err := tx.Tx.Commit()
	tx.counts.transactionReturned(tx.conn, "commit", err)
	return err
}

var (
	_ driver.ConnBeginTx        = (*controlledSQLConn)(nil)
	_ driver.ConnPrepareContext = (*controlledSQLConn)(nil)
	_ driver.ExecerContext      = (*controlledSQLConn)(nil)
	_ driver.QueryerContext     = (*controlledSQLConn)(nil)
	_ driver.Pinger             = (*controlledSQLConn)(nil)
	_ driver.NamedValueChecker  = (*controlledSQLConn)(nil)
	_ driver.SessionResetter    = (*controlledSQLConn)(nil)
)

type controlledSQLFakeTx struct{ rollbackError error }

func (tx controlledSQLFakeTx) Commit() error   { return nil }
func (tx controlledSQLFakeTx) Rollback() error { return tx.rollbackError }

func TestControlledSQLDriverTransactionReturns(t *testing.T) {
	c := &controlledDriverSQLCounts{}
	conn := &pgx.Conn{}
	other := &pgx.Conn{}
	c.TraceQueryStart(context.Background(), conn, pgx.TraceQueryStartData{SQL: "rollback"})
	c.transactionReturned(other, "rollback", context.Canceled)
	if c.snapshot().InFlight != 1 {
		t.Fatal("another connection must not close an outstanding rollback")
	}
	tx := controlledSQLTx{Tx: controlledSQLFakeTx{rollbackError: context.Canceled}, conn: conn, counts: c}
	if !errors.Is(tx.Rollback(), context.Canceled) {
		t.Fatal("transaction return error changed")
	}
	ctx := c.TraceQueryStart(context.Background(), conn, pgx.TraceQueryStartData{SQL: "commit"})
	c.TraceQueryEnd(ctx, conn, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("COMMIT")})
	if tx.Commit() != nil {
		t.Fatal("normal transaction return changed")
	}
	result := c.snapshot()
	if result.InFlight != 0 || result.InvalidEnd != 0 || result.TransactionReturnReconciliations != 1 ||
		result.Categories["other"].Calls != 2 || result.Categories["other"].ServerCommandCompletions != 1 ||
		result.Categories["other"].UnconfirmedCancellations != 1 {
		t.Fatal("actual rollback error was lost, double counted or converted to a server acknowledgment")
	}
}

// database/sql can close canceled rows in its own goroutine after the caller
// returns. Wait only for instrumentation completion, without issuing a query or
// changing the measured request deadline or response duration.
func (c *controlledDriverSQLCounts) waitForDrain(ctx context.Context) bool {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if c.snapshot().InFlight == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func TestControlledSQLDriverDrain(t *testing.T) {
	c := &controlledDriverSQLCounts{}
	span := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if c.waitForDrain(canceled) || c.snapshot().InFlight != 1 {
		t.Fatal("a canceled observation must not erase an outstanding call")
	}
	finished := make(chan bool, 1)
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	go func() { finished <- c.waitForDrain(ctx) }()
	c.TraceQueryEnd(span, nil, pgx.TraceQueryEndData{Err: context.Canceled})
	if !<-finished || c.snapshot().Categories["other"].UnconfirmedCancellations != 1 {
		t.Fatal("a delayed canceled row did not drain with its uncertainty retained")
	}
}

func TestControlledSQLDriverAcknowledgments(t *testing.T) {
	c := &controlledDriverSQLCounts{}
	preflight := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	if c.reset() {
		t.Fatal("cannot erase an in-flight preflight query")
	}
	c.TraceQueryEnd(preflight, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})
	if !c.reset() {
		t.Fatal("completed preflight did not drain")
	}
	start := func(sql string, args ...any) context.Context {
		return c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: sql, Args: args})
	}
	c.TraceQueryEnd(start("SELECT paradedb.score(id) WHERE content ||| $1"), nil,
		pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 0")})
	c.TraceQueryEnd(start("SELECT embedding <=> $1"), nil, pgx.TraceQueryEndData{Err: context.DeadlineExceeded})
	c.TraceQueryEnd(start("SELECT id"), nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "57014"}})
	c.TraceQueryEnd(start("SELECT $1", "private argument containing <=> paradedb.score(x) |||"), nil,
		pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})
	c.TraceQueryEnd(start("SELECT 2"), nil, pgx.TraceQueryEndData{})
	c.TraceQueryEnd(start("SELECT 3"), nil, pgx.TraceQueryEndData{Err: errors.New("unconfirmed client error")})
	result := c.snapshot()
	if result.InFlight != 0 || result.InvalidEnd != 0 || result.Categories["bm25"].ServerCommandCompletions != 1 ||
		result.Categories["vector"].UnconfirmedCancellations != 1 || result.Categories["other"].Calls != 4 ||
		result.Categories["other"].ServerErrorResponses != 1 ||
		result.Categories["other"].ServerCommandCompletions != 1 ||
		result.Categories["other"].NoCommandTagNoError != 1 || result.Categories["other"].UnconfirmedClientErrors != 1 {
		t.Fatal("server acknowledgments, parameter isolation or uncertainty counts were misclassified")
	}
}

func TestControlledSQLDriverConcurrentCounts(t *testing.T) {
	c := &controlledDriverSQLCounts{}
	var pending sync.WaitGroup
	for i := 0; i < 100; i++ {
		pending.Go(func() {
			ctx := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT id"})
			c.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})
		})
	}
	pending.Wait()
	result := c.snapshot()
	if result.InFlight != 0 || result.InvalidEnd != 0 || result.Categories["other"].ServerCommandCompletions != 100 {
		t.Fatal("concurrent driver completion events were lost")
	}
	if !c.reset() || len(c.snapshot().Categories) != 0 {
		t.Fatal("preflight counters were not excluded")
	}
}

// Synthetic hook calls only: no connector, SQL execution, network or provider.
func TestControlledSQLDriverObservationHookBoundaries(t *testing.T) {
	c := &controlledDriverSQLCounts{stackMode: "none"}
	ctx := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{
		SQL: "SELECT paradedb.score(id) WHERE content ||| $1", Args: []any{"private"},
	})
	span := ctx.Value(controlledDriverSpanKey{}).(*controlledDriverSpan)
	span.startedAt = time.Now().Add(-20 * time.Millisecond)
	before := c.snapshot()
	if before.InFlight != 1 || before.Categories["bm25"].Observation.TraceEnds != 0 || c.reset() {
		t.Fatal("an open row stream must remain outstanding, not a completed zero-duration query")
	}
	c.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 7")})
	result := c.snapshot()
	observed := result.Categories["bm25"].Observation
	if observed.TraceEnds != 1 || observed.DurationNanos < int64(20*time.Millisecond) ||
		observed.MaxDurationNanos != observed.DurationNanos || observed.SelectRows != 7 ||
		observed.SelectRowAckCalls != 1 || observed.RowsUnknownCalls != 0 ||
		result.InFlight != 0 || result.StackCaptures != 0 {
		t.Fatal("actual hook duration or acknowledged SELECT rows were not recorded")
	}
	for _, statement := range result.Statements {
		if statement.Counts.Observation != observed || len(statement.Callers) != 0 {
			t.Fatal("statement and category totals differ or none mode captured a stack")
		}
	}
	c.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: context.Canceled})
	after := c.snapshot()
	if after.InvalidEnd != 1 || after.Categories["bm25"].Observation != observed {
		t.Fatal("duplicate End must not change duration, error or row totals")
	}
}

func TestControlledSQLDriverObservationRowsAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name, tag                                               string
		err                                                     error
		selectCalls, selectRows, otherCalls, otherRows, unknown int64
		errors, canceled, deadline, serverCanceled              int64
	}{
		{name: "known_select_zero", tag: "SELECT 0", selectCalls: 1},
		{name: "select", tag: "SELECT 4", selectCalls: 1, selectRows: 4},
		{name: "update", tag: "UPDATE 2", otherCalls: 1, otherRows: 2},
		{name: "insert", tag: "INSERT 0 3", otherCalls: 1, otherRows: 3},
		{name: "copy", tag: "COPY 9", otherCalls: 1, otherRows: 9},
		{name: "commit_has_no_row_count", tag: "COMMIT", unknown: 1},
		{name: "empty_success", unknown: 1},
		{name: "canceled", err: context.Canceled, unknown: 1, errors: 1, canceled: 1},
		{name: "deadline", err: context.DeadlineExceeded, unknown: 1, errors: 1, deadline: 1},
		{name: "server_57014", err: &pgconn.PgError{Code: "57014"}, unknown: 1, errors: 1, serverCanceled: 1},
		{name: "client_error", err: errors.New("synthetic private error"), unknown: 1, errors: 1},
		{
			name: "tag_with_error", tag: "SELECT 2", err: context.Canceled,
			selectCalls: 1, selectRows: 2, errors: 1, canceled: 1,
		},
		{name: "missing_number", tag: "SELECT", unknown: 1},
		{name: "negative", tag: "SELECT -1", unknown: 1},
		{name: "overflow", tag: "SELECT 999999999999999999999999999999", unknown: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &controlledDriverSQLCounts{stackMode: "none"}
			ctx := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT $1"})
			c.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag(tc.tag), Err: tc.err})
			entry := c.snapshot().Categories["other"]
			o := entry.Observation
			if o.TraceEnds != 1 || o.DurationNanos < 0 || o.SelectRowAckCalls != tc.selectCalls ||
				o.SelectRows != tc.selectRows || o.OtherRowAckCalls != tc.otherCalls || o.OtherRows != tc.otherRows ||
				o.RowsUnknownCalls != tc.unknown || o.Errors != tc.errors || o.CanceledErrors != tc.canceled ||
				o.DeadlineErrors != tc.deadline || o.ServerQueryCanceledErrors != tc.serverCanceled {
				t.Fatalf("unexpected fixed observation: %+v", o)
			}
			if tc.tag != "" && entry.ServerCommandCompletions != 1 {
				t.Fatal("new measurements must preserve original nonempty-tag acknowledgment precedence")
			}
		})
	}
}

func TestControlledSQLDriverObservationCanceledStreamAndReconciliation(t *testing.T) {
	c := &controlledDriverSQLCounts{stackMode: "none"}
	ctx := c.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if c.waitForDrain(canceled) || c.snapshot().Categories["other"].Observation.TraceEnds != 0 {
		t.Fatal("caller cancellation alone is not a driver End or an acknowledged result")
	}
	c.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: context.Canceled})
	conn := &pgx.Conn{}
	c.TraceQueryStart(context.Background(), conn, pgx.TraceQueryStartData{SQL: "rollback"})
	c.transactionReturned(conn, "rollback", context.Canceled)
	result := c.snapshot()
	o := result.Categories["other"].Observation
	if result.InFlight != 0 || result.TransactionReturnReconciliations != 1 ||
		o.TraceEnds != 1 || o.TransactionReturnsWithoutTraceEnd != 1 || o.RowsUnknownCalls != 2 ||
		o.CanceledErrors != 2 || result.Categories["other"].UnconfirmedCancellations != 2 {
		t.Fatal("transaction-return reconciliation must not masquerade as a real QueryEnd duration")
	}
	if !c.reset() || len(c.snapshot().Categories) != 0 {
		t.Fatal("drained preflight measurements were not reset")
	}
}
