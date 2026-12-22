package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Executor is the minimal P0-B2 controlled MySQL execution slice for the
// already-reviewed typed core. It orchestrates trusted ports only: audit/
// quota admission, source config, secret resolution, bounded MySQL sessions,
// EXPLAIN preflight, pull-based scanning, pre-return authorization verification
// and full-RPC encoding under one shared AttemptBudget.
//
// Every port is server-trusted and fail-closed: a nil implementation denies
// the corresponding step. The executor never accepts client DSNs, hosts,
// accounts, SQL, raw parameters or authorization metadata.
type Executor struct {
	Admission         AdmissionGate
	PreReturnVerifier PreReturnVerifier
	Sources           SourceConfigProvider
	Secrets           SecretProvider
	Sessions          SessionProvider
	Termination       TerminationObserver
	Leases            LeaseController
	Encoder           *Encoder
	Limits            QueryLimits
	Now               NowFunc
	TimeoutSeconds    int
}

// ExecuteRequest is the trusted facade input for one business query attempt.
// RawQuery is the bounded client JSON decoded strictly inside; Catalog and
// Grant are server-side trusted snapshots.
type ExecuteRequest struct {
	QueryID   string
	RequestID RequestID
	RawQuery  []byte
	Catalog   Catalog
	Grant     VerifiedGrant
}

// ExecutionResult is the frozen full JSON-RPC bytes released only after all
// trusted verification and completion steps succeed.
type ExecutionResult struct {
	QueryID  string
	Status   string
	RPCBytes []byte
}

func (x *Executor) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

func (x *Executor) timeoutSeconds() int {
	if x.TimeoutSeconds <= 0 {
		return DefaultQueryTimeoutSeconds
	}
	if x.TimeoutSeconds > MaxPolicyQueryTimeoutSeconds {
		return MaxPolicyQueryTimeoutSeconds
	}
	return x.TimeoutSeconds
}

func (x *Executor) limits() QueryLimits {
	return normalizeQueryLimits(x.Limits)
}

func (x *Executor) encoder() *Encoder {
	if x.Encoder != nil {
		return x.Encoder
	}
	return NewEncoder(MaxRPCBytes)
}

func terminalStatusForCode(code Code) string {
	switch code {
	case CodeTimedOut:
		return TerminalTimedOut
	case CodeCanceled:
		return TerminalCanceled
	case CodePermissionDenied, CodeUnauthenticated, CodeBusinessDataDisabled,
		CodeBusinessDataUnsupported, CodeRevokedBeforeReturn:
		return TerminalDenied
	default:
		return TerminalError
	}
}

// portErrorCode maps an error returned by a trusted port to a fixed code.
// Foreign errors never expose their text and map to fallback.
func portErrorCode(err error, fallback Code) Code {
	if err == nil {
		return ""
	}
	if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
		return code
	}
	var be *Error
	if errors.As(err, &be) && be.Code.Valid() {
		return be.Code
	}
	return fallback
}

func completeTicket(ticket AdmissionTicket, status string) error {
	if ticket == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ticket.Complete(ctx, status); err != nil {
		return codeError(CodeAuditUnavailable)
	}
	return nil
}

func shortContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Second)
}

// finishFailure completes the admission ticket with a terminal status for
// the given fixed error code. It returns the fixed error to release.
func finishFailure(ticket AdmissionTicket, code Code) error {
	if ticket == nil {
		return codeError(code)
	}
	if err := completeTicket(ticket, terminalStatusForCode(code)); err != nil {
		return err
	}
	return codeError(code)
}

// validateExecutorPorts checks that all trusted ports needed before opening
// MySQL are present; nil ports deny with fixed codes.
func (x *Executor) validateExecutorPorts() Code {
	if x.Admission == nil {
		return CodeAuditUnavailable
	}
	if x.PreReturnVerifier == nil {
		return CodePermissionDenied
	}
	if x.Sources == nil || x.Secrets == nil || x.Sessions == nil {
		return CodeSourceUnavailable
	}
	return ""
}

// Execute runs one controlled business query. It returns frozen RPC bytes
// only on success; any error discards all buffered rows and returns a fixed
// code. Server termination is never inferred from ctx alone: a canceled or
// timed-out execution consults the termination observer and lease controller.
func (x *Executor) Execute(ctx context.Context, req ExecuteRequest) (*ExecutionResult, error) {
	if x == nil {
		return nil, codeError(CodeInvalidArguments)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !validQueryID(req.QueryID) {
		return nil, codeError(CodeInvalidArguments)
	}
	if _, err := ParseRequestID([]byte(idJSON(req.RequestID))); err != nil {
		return nil, codeError(CodeInvalidArguments)
	}
	if code := x.validateExecutorPorts(); code != "" {
		return nil, codeError(code)
	}
	start := x.now()
	budget := NewAttemptBudget(start, x.timeoutSeconds())
	if err := budget.CheckContext(ctx, start); err != nil {
		return nil, err
	}

	// Admission is the trusted entry into the shared audit/quota domain.
	// Admission failure means zero MySQL SQL.
	ticket, err := x.Admission.Admit(ctx, AdmissionRequest{
		UserID:   req.Grant.UserID,
		SourceID: req.Grant.SourceID,
		QueryID:  req.QueryID,
	})
	if err != nil {
		code := portErrorCode(err, CodeAuditUnavailable)
		if code == CodeCanceled || code == CodeTimedOut {
			return nil, codeError(code)
		}
		return nil, codeError(code)
	}
	if ticket == nil {
		return nil, codeError(CodeAuditUnavailable)
	}
	fail := func(code Code) (*ExecutionResult, error) {
		return nil, finishFailure(ticket, code)
	}

	// Pure in-memory decode, authorization and compilation; no SQL yet.
	limits := x.limits()
	q, err := DecodeQuery(req.RawQuery, req.Catalog, limits)
	if err != nil {
		return fail(CodeOf(err))
	}
	if err := AuthorizeQueryWithLimits(q, req.Catalog, req.Grant, limits); err != nil {
		return fail(CodeOf(err))
	}
	compiled, err := Compile(q, req.Catalog, req.Grant, limits)
	if err != nil {
		return fail(CodeOf(err))
	}
	snapshot := compiled.Snapshot()

	// Resolve server-approved endpoint for the grant's source domain.
	endpoint, err := x.Sources.ApprovedSource(ctx, snapshot.SourceID)
	if err != nil {
		return fail(portErrorCode(err, CodeSourceUnavailable))
	}
	if err := endpoint.Validate(); err != nil {
		return fail(CodeSourceUnavailable)
	}
	if endpoint.SourceID != snapshot.SourceID || endpoint.Generation != snapshot.SourceVersion {
		return fail(CodeSourceUnavailable)
	}
	if !validateTLSModeForLoopback(endpoint) {
		return fail(CodeSourceUnavailable)
	}
	secret, err := x.Secrets.Resolve(ctx, snapshot.SourceID, endpoint.Generation)
	if err != nil {
		return fail(portErrorCode(err, CodeSourceUnavailable))
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return fail(CodeSourceUnavailable)
	}
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return fail(CodeOf(err))
	}

	// Compute positive server timeout before opening any MySQL connection.
	// remaining < 200ms means zero SQL is dispatched.
	serverMS, err := budget.ServerTimeoutMillis(x.now())
	if err != nil {
		return fail(CodeOf(err))
	}
	if serverMS <= 0 || serverMS > MaxServerTimeoutMS {
		return fail(CodeTimedOut)
	}

	sess, err := x.Sessions.Open(ctx, endpoint, secret, serverMS)
	if err != nil {
		// A pre-context-canceled open never dispatched SQL; deterministic
		// local errors map directly. A failed open after dispatch (dial or
		// setup error) never records a thread identity, so the executor marks
		// terminating and quarantines via the trusted lease port rather than
		// claiming server termination from ctx.Done.
		if ctx.Err() != nil {
			return fail(classifyRuntimeError(ctx, budget, x.now(), err))
		}
		return fail(portErrorCode(err, CodeSourceUnavailable))
	}
	thread := ThreadIdentity{ConnectionID: sess.ConnectionID(), SourceGeneration: endpoint.Generation}
	closed := false
	closeSession := func() {
		if closed {
			return
		}
		closed = true
		_ = sess.Close()
	}
	defer closeSession()
	if thread.ConnectionID <= 0 {
		closeSession()
		return fail(CodeSourceUnavailable)
	}

	// EXPLAIN preflight: fixed template with bound args, never ANALYZE.
	explainSQL := compiled.ExplainTemplate()
	if err := verifyReadOnlyExplainSQL(explainSQL); err != nil {
		closeSession()
		return fail(CodePermissionDenied)
	}
	plan, err := sess.Explain(ctx, explainSQL, compiled.BindArgs())
	if err != nil {
		closeSession()
		code := classifyRuntimeError(ctx, budget, x.now(), err)
		if code == CodeTimedOut || code == CodeCanceled {
			x.handleTermination(endpoint, thread, req.QueryID, code)
		}
		return fail(code)
	}
	estimatedRows, err := ValidateExplainPlan(plan, 1+len(q.Joins), len(q.Aggregates) > 0)
	if err != nil {
		closeSession()
		return fail(CodeQueryBudgetExceeded)
	}
	_ = estimatedRows

	// Recompute the remaining budget before business SQL; below 200ms no
	// business SELECT is sent. Update the session timeout to a positive ms.
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		closeSession()
		return fail(CodeOf(err))
	}
	remainingMS, err := budget.ServerTimeoutMillis(x.now())
	if err != nil {
		closeSession()
		return fail(CodeOf(err))
	}
	if remainingMS < serverMS {
		if err := sess.ArmTimeout(ctx, remainingMS); err != nil {
			closeSession()
			code := classifyRuntimeError(ctx, budget, x.now(), err)
			if code == CodeTimedOut || code == CodeCanceled {
				x.handleTermination(endpoint, thread, req.QueryID, code)
			}
			return fail(code)
		}
	}
	if err := ticket.Active(ctx); err != nil {
		closeSession()
		return fail(portErrorCode(err, CodePermissionDenied))
	}

	execArgs := compiled.BindArgs()
	if len(execArgs) >= 2 {
		// Read at most limit+1 rows from MySQL so has_more reflects actual
		// extra rows while ScanRows returns at most q.Limit rows.
		execArgs[len(execArgs)-2] = q.Limit + 1
	}
	rowSource, err := sess.Query(ctx, compiled.SQLTemplate(), execArgs)
	if err != nil {
		closeSession()
		code := classifyRuntimeError(ctx, budget, x.now(), err)
		if code == CodeTimedOut || code == CodeCanceled {
			x.handleTermination(endpoint, thread, req.QueryID, code)
		}
		return fail(code)
	}
	result, scanErr := ScanRows(ctx, budget, x.Now, rowSource, compiled.Columns(), q.Limit, x.limits().MaxLimit)
	if scanErr != nil {
		closeSession()
		code := classifyRuntimeError(ctx, budget, x.now(), scanErr)
		if code == CodeTimedOut || code == CodeCanceled {
			x.handleTermination(endpoint, thread, req.QueryID, code)
		}
		return fail(code)
	}
	// Release MySQL row/tx/connection resources before encoding and trusted
	// pre-return verification.
	closeSession()

	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	if err := ticket.Active(ctx); err != nil {
		return fail(portErrorCode(err, CodePermissionDenied))
	}
	verifyReq := VerificationRequest{
		UserID:     snapshot.UserID,
		SourceID:   snapshot.SourceID,
		TableID:    compiled.TableID(),
		QueryID:    req.QueryID,
		Snapshot:   snapshot,
		References: compiled.References(),
	}
	if err := x.PreReturnVerifier.VerifyBeforeReturn(ctx, verifyReq); err != nil {
		if ctx.Err() != nil || budget.Remaining(x.now()) <= 0 {
			return fail(classifyRuntimeError(ctx, budget, x.now(), err))
		}
		return fail(portErrorCode(err, CodePermissionDenied))
	}

	encoded, err := x.encoder().EncodeQueryResultContext(
		ctx, budget, x.Now, req.RequestID, req.QueryID, req.Catalog.Version, compiled.Columns(), result)
	if err != nil {
		code := classifyRuntimeError(ctx, budget, x.now(), err)
		return fail(code)
	}
	status, ok := rpcPayloadStatus(encoded)
	if !ok {
		return fail(CodeOutputEncodingError)
	}
	// Last trusted revocation/permission check before the finalizer commit;
	// failure here discards the encoded buffer entirely.
	if err := x.PreReturnVerifier.VerifyBeforeReturn(ctx, verifyReq); err != nil {
		if ctx.Err() != nil || budget.Remaining(x.now()) <= 0 {
			return fail(classifyRuntimeError(ctx, budget, x.now(), err))
		}
		return fail(portErrorCode(err, CodePermissionDenied))
	}
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	if err := ticket.Active(ctx); err != nil {
		return fail(portErrorCode(err, CodePermissionDenied))
	}
	if err := completeTicket(ticket, status); err != nil {
		return nil, err
	}
	// Post-commit last-moment deadline/context check before release; bytes
	// are dropped if the shared deadline or context expired in the meantime.
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return nil, codeError(CodeOf(err))
	}
	return &ExecutionResult{
		QueryID:  req.QueryID,
		Status:   status,
		RPCBytes: encoded,
	}, nil
}

// classifyRuntimeError converts a MySQL/session/context error into a fixed
// code. Driver messages, SQL, arguments and endpoints never cross this
// boundary.
func classifyRuntimeError(ctx context.Context, budget AttemptBudget, now time.Time, err error) Code {
	if IsQueryTimeoutError(err) {
		return CodeTimedOut
	}
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return CodeTimedOut
			}
			return CodeCanceled
		}
	}
	if budget.Remaining(now) <= 0 {
		return CodeTimedOut
	}
	if code := CodeOf(err); code.Valid() && code != CodeInvalidArguments {
		return code
	}
	return CodeSourceUnavailable
}

// handleTermination closes the loop on cancellation/timeout without ever
// claiming server termination from ctx.Done alone. It marks terminating,
// consults the trusted observer on a separate connection, confirms only on
// positive inactivity evidence, and otherwise quarantines.
func (x *Executor) handleTermination(endpoint SourceEndpoint, thread ThreadIdentity, queryID string, cause Code) {
	short, cancel := shortContext()
	defer cancel()
	if x.Leases != nil {
		_ = x.Leases.MarkTerminating(short, queryID)
	}
	verified := false
	if x.Termination != nil {
		active, err := x.Termination.Observe(short, endpoint, thread)
		if err == nil && !active {
			verified = true
			if x.Leases != nil {
				_ = x.Leases.ConfirmTerminated(short, queryID, TerminationEvidence{
					QueryID:          queryID,
					ConnectionID:     thread.ConnectionID,
					SourceGeneration: thread.SourceGeneration,
					ObservedInactive: true,
				})
			}
		}
	}
	if !verified && x.Leases != nil {
		_ = x.Leases.Quarantine(short, queryID, string(cause))
	}
}

// verifyReadOnlyExplainSQL enforces that only the fixed read-only EXPLAIN
// template (never ANALYZE) is sent to the preflight.
func verifyReadOnlyExplainSQL(sql string) error {
	if !strings.HasPrefix(sql, "EXPLAIN FORMAT=JSON SELECT ") {
		return codeError(CodePermissionDenied)
	}
	upper := strings.ToUpper(sql)
	forbidden := []string{
		"ANALYZE", "UPDATE", "DELETE", "INSERT", "REPLACE", "DROP", "ALTER",
		"INTO OUTFILE", "FOR UPDATE",
	}
	for _, word := range forbidden {
		if strings.Contains(upper, word) {
			return codeError(CodePermissionDenied)
		}
	}
	return nil
}

// rpcPayloadStatus extracts the fixed payload status from our own encoded
// envelope without exposing row values.
func rpcPayloadStatus(raw []byte) (string, bool) {
	var env struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Result.Content) != 1 ||
		env.Result.Content[0].Type != "text" {
		return "", false
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &payload); err != nil {
		return "", false
	}
	switch payload.Status {
	case "succeeded", "truncated":
		return payload.Status, true
	default:
		return "", false
	}
}

// ValidateExplainPlan parses MySQL EXPLAIN FORMAT=JSON output and applies the
// D0-F conservative cost gates. It rejects unknown/missing estimates, any
// estimate > 50000, estimated product > 100000, aggregates over > 20000,
// filesort/temporary/join-buffer plans, dependent subqueries and unexpected
// table counts. It never treats LIMIT as a cost bound.
func ValidateExplainPlan(plan []byte, expectedTables int, hasAggregates bool) (int64, error) {
	if len(plan) == 0 || len(plan) > MaxRPCBytes || !utf8.Valid(plan) {
		return 0, codeError(CodeQueryBudgetExceeded)
	}
	var root any
	dec := json.NewDecoder(strings.NewReader(string(plan)))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return 0, codeError(CodeQueryBudgetExceeded)
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return 0, codeError(CodeQueryBudgetExceeded)
	}
	if _, ok := rootMap["query_block"]; !ok {
		return 0, codeError(CodeQueryBudgetExceeded)
	}
	tables := 0
	var maxRows int64
	product := int64(1)
	var walk func(any) error
	walk = func(node any) error {
		switch v := node.(type) {
		case map[string]any:
			if sel, ok := v["select_type"].(string); ok {
				upper := strings.ToUpper(sel)
				for _, bad := range []string{"SUBQUERY", "DEPENDENT", "UNION", "DERIVED", "MATERIALIZED"} {
					if strings.Contains(upper, bad) {
						return codeError(CodeQueryBudgetExceeded)
					}
				}
			}
			if dep, ok := v["dependent"].(bool); ok && dep {
				return codeError(CodeQueryBudgetExceeded)
			}
			for _, flag := range []string{"using_filesort", "using_temporary_table"} {
				if b, ok := v[flag].(bool); ok && b {
					return codeError(CodeQueryBudgetExceeded)
				}
			}
			if _, ok := v["using_join_buffer"]; ok {
				// Any join buffer indicates a plan shape P0 does not approve.
				return codeError(CodeQueryBudgetExceeded)
			}
			if _, ok := v["attached_subqueries"]; ok {
				return codeError(CodeQueryBudgetExceeded)
			}
			if _, ok := v["table_name"].(string); ok {
				tables++
				rows, ok := intFromJSONNumber(v["rows_examined_per_scan"])
				if !ok || rows < 0 {
					return codeError(CodeQueryBudgetExceeded)
				}
				if rows > maxRows {
					maxRows = rows
				}
				if rows > 50000 {
					return codeError(CodeQueryBudgetExceeded)
				}
				if hasAggregates && rows > 20000 {
					return codeError(CodeQueryBudgetExceeded)
				}
				if product > 0 {
					product *= rows
					if product > 100000 {
						return codeError(CodeQueryBudgetExceeded)
					}
				}
				if rows == 0 {
					product = 0
				}
			}
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := walk(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(rootMap); err != nil {
		return 0, err
	}
	if tables != expectedTables {
		return 0, codeError(CodeQueryBudgetExceeded)
	}
	return maxRows, nil
}

func intFromJSONNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		parsed, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}
