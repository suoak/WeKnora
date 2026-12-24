package businessdata

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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
	// Alerts is an optional content-free fixed-code alert sink.
	Alerts         AlertSink
	Encoder        *Encoder
	Limits         QueryLimits
	Now            NowFunc
	TimeoutSeconds int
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
	if x.Admission == nil || x.Leases == nil {
		return CodeAuditUnavailable
	}
	if x.PreReturnVerifier == nil || x.Termination == nil {
		return CodePermissionDenied
	}
	if x.Sources == nil || x.Secrets == nil || x.Sessions == nil {
		return CodeSourceUnavailable
	}
	return ""
}

// Execute runs one controlled business query. It returns frozen RPC bytes
// only on success; any error discards all buffered rows and returns a fixed
// code. All blocking ports and the session receive a single derived
// attemptCtx bounded by min(parent deadline, attempt deadline). Any failure
// after SQL may have been dispatched fences the transport and runs the
// durable termination state machine; capacity is released only after a
// durably confirmed termination.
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
	// Derive one absolute attempt context: min(parent absolute deadline,
	// attempt remaining deadline as observed by the shared clock). Every
	// blocking port and the session use it; a long/no parent deadline is
	// capped at the attempt total (max 5s) and a shorter parent deadline wins
	// because context.WithDeadline keeps the earlier deadline.
	remaining := budget.Remaining(x.now())
	if remaining <= 0 {
		return nil, codeError(CodeTimedOut)
	}
	if remaining > MaxAttemptTotal {
		remaining = MaxAttemptTotal
	}
	attemptDeadline := time.Now().Add(remaining)
	attemptCtx, cancelAttempt := context.WithDeadline(ctx, attemptDeadline)
	defer cancelAttempt()
	_ = start

	// Admission is the trusted entry into the shared audit/quota domain.
	// Admission failure means zero MySQL SQL.
	ticket, err := x.Admission.Admit(attemptCtx, AdmissionRequest{
		UserID:   req.Grant.UserID,
		SourceID: req.Grant.SourceID,
		QueryID:  req.QueryID,
	})
	if err != nil {
		code := portErrorCode(err, CodeAuditUnavailable)
		return nil, codeError(code)
	}
	if ticket == nil {
		return nil, codeError(CodeAuditUnavailable)
	}
	if ticket.QueryID() != req.QueryID {
		return nil, codeError(CodeAuditUnavailable)
	}
	fail := func(code Code) (*ExecutionResult, error) {
		return nil, finishFailure(ticket, code)
	}
	// A terminal audit must not finalize an unknown lease before durable
	// isolation exists. Quarantine retains capacity; only confirmation can
	// authorize release. Failed isolation writes leave the ticket unfinished.
	failAfterTermination := func(code Code, out TerminationOutcome) (*ExecutionResult, error) {
		if !out.Confirmed && !out.Quarantined {
			return nil, codeError(code)
		}
		return fail(code)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	// Ticket must be active before any MySQL SQL (and before opening any
	// connection); a revoked/expired/unknown ticket dispatches zero SQL.
	if err := x.ticketActive(attemptCtx, ticket); err != nil {
		return fail(portErrorCode(err, CodePermissionDenied))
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
	endpoint, err := x.Sources.ApprovedSource(attemptCtx, snapshot.SourceID)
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
	secret, err := x.Secrets.Resolve(attemptCtx, snapshot.SourceID, endpoint.Generation)
	if err != nil {
		return fail(portErrorCode(err, CodeSourceUnavailable))
	}
	if secret.Username == "" || secret.Generation != endpoint.Generation {
		return fail(CodeSourceUnavailable)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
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

	openResult, err := x.Sessions.Open(attemptCtx, endpoint, secret, serverMS)
	if err != nil {
		var soe *SessionOpenError
		if errors.As(err, &soe) && soe.TrustedNotDispatched() {
			// Provider explicitly proves no SQL was sent; capacity already
			// released by the provider. This is the only non-dispatched
			// path that may complete without termination/quarantine.
			if soe.Code == CodeCanceled || soe.Code == CodeTimedOut {
				return fail(soe.Code)
			}
			return fail(portErrorCode(soe, CodeSourceUnavailable))
		}
		// Anything else (typed dispatched failure, zero/invalid thread,
		// missing holder, untyped error or wrapped/foreign implementation)
		// has unknown dispatch state: fence any holder, mark terminating and
		// quarantine; retain capacity unless durably confirmed.
		var holder ExecSession
		var thread ThreadIdentity
		code := CodeInvalidArguments
		if errors.As(err, &soe) && soe != nil {
			holder = soe.Holder
			thread = soe.Thread
			if soe.Code.Valid() {
				code = soe.Code
			}
		}
		if !code.Valid() || code == CodeInvalidArguments {
			code = classifyRuntimeError(attemptCtx, budget, x.now(), err)
		}
		outcome := x.handleTermination(endpoint, holder, thread, req.QueryID, code)
		if holder != nil && outcome.Confirmed {
			x.releaseHolder(holder)
		}
		return failAfterTermination(code, outcome)
	}
	sess := openResult
	thread := ThreadIdentity{SourceGeneration: endpoint.Generation}
	if usableSession(sess) {
		thread.ConnectionID = sess.ConnectionID()
	}
	if thread.ConnectionID <= 0 {
		outcome := x.handleTermination(endpoint, sess, thread, req.QueryID, CodeSourceUnavailable)
		return failAfterTermination(CodeSourceUnavailable, outcome)
	}

	// Any failure after this point fences the transport and runs the
	// termination state machine; capacity is released only on durable
	// confirmation. A clean completion uses releaseClean below.
	fenceAndTerminate := func(code Code) (*ExecutionResult, error) {
		outcome := x.handleTermination(endpoint, sess, thread, req.QueryID, code)
		if outcome.Confirmed {
			x.releaseHolder(sess)
		}
		return failAfterTermination(code, outcome)
	}

	// EXPLAIN preflight: fixed template with bound args, never ANALYZE.
	explainSQL := compiled.ExplainTemplate()
	if err := verifyReadOnlyExplainSQL(explainSQL); err != nil {
		return fenceAndTerminate(CodePermissionDenied)
	}
	if err := x.preDispatch(attemptCtx, budget, ticket); err != nil {
		// No SQL dispatched yet after Open: fence transport, release clean
		// only if the provider can cleanly fence; a ticket revocation before
		// any SQL does not need termination evidence if nothing was sent,
		// but Open setup SQL was sent, so fence+terminate conservatively.
		return fenceAndTerminate(CodeOf(err))
	}
	plan, err := sess.Explain(attemptCtx, explainSQL, compiled.BindArgs())
	if err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		return fenceAndTerminate(code)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fenceAndTerminate(CodeOf(err))
	}
	if _, err := ValidateExplainPlan(plan, 1+len(q.Joins), len(q.Aggregates) > 0); err != nil {
		return fenceAndTerminate(CodeQueryBudgetExceeded)
	}

	// Recompute remaining budget and positive server timeout before the
	// business SELECT; <200ms remaining sends zero new SELECT. Re-check
	// ticket activity and re-arm/read back the timeout.
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fenceAndTerminate(CodeOf(err))
	}
	if err := x.ticketActive(attemptCtx, ticket); err != nil {
		return fenceAndTerminate(portErrorCode(err, CodePermissionDenied))
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fenceAndTerminate(CodeOf(err))
	}
	// Arm the positive server timeout and read it back, then re-read the
	// real current clock: remaining must still be >=200ms and the armed
	// millisecond value must not exceed the remaining budget. Conservative
	// effective budget: reserve a bounded dispatch allowance out of
	// MAX_EXECUTION_TIME so the final blocking ticket revalidation RTT can
	// complete while the armed value remains <= the remaining attempt budget.
	// Re-arms only tighten (never widen) the armed millisecond value; a
	// blocking revalidation that costs more than the reserve raises the
	// reserve by the observed overshoot and re-arms, and after three passes
	// the executor still refuses with zero SQL and an intact 200ms window.
	const dispatchReserveMS = 50
	minStartMS := int(MinRemainingToStart / time.Millisecond)
	reserveMS := dispatchReserveMS
	armedMS := 0
	for attempt := 0; attempt < 3; attempt++ {
		remainingMS, err := budget.ServerTimeoutMillis(x.now())
		if err != nil || remainingMS < 1 {
			return fenceAndTerminate(CodeTimedOut)
		}
		// The effective server budget is remaining minus the reserved
		// dispatch allowance. When little budget is left, the reserve is
		// capped so the effective timeout never falls below the 200ms start
		// floor and the armed value still never exceeds remaining.
		appliedReserveMS := reserveMS
		if maxReserve := remainingMS - minStartMS; appliedReserveMS > maxReserve {
			appliedReserveMS = maxReserve
		}
		effectiveMS := remainingMS - appliedReserveMS
		if effectiveMS < 1 {
			effectiveMS = 1
		}
		if armedMS > 0 && effectiveMS > armedMS {
			effectiveMS = armedMS
		}
		if err := sess.ArmTimeout(attemptCtx, effectiveMS); err != nil {
			code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
			return fenceAndTerminate(code)
		}
		armedMS = effectiveMS
		// Ticket revalidation is a blocking trusted port; the budget and
		// 200ms dispatch threshold are re-checked against the real clock
		// after it returns, immediately before the actual SELECT dispatch.
		if err := x.ticketActive(attemptCtx, ticket); err != nil {
			return fenceAndTerminate(portErrorCode(err, CodePermissionDenied))
		}
		afterMS, err := budget.ServerTimeoutMillis(x.now())
		if err != nil || afterMS < 1 {
			return fenceAndTerminate(CodeTimedOut)
		}
		// Safe when the blocking ticket revalidation cost no more than the
		// applied reserve: afterMS remains >= armedMS. A costly check raises
		// the reserve by the observed overshoot and re-arms (never widening
		// the armed value); there is no zero-elapsed-time requirement because
		// a real clock always advances.
		elapsedMS := remainingMS - afterMS
		if elapsedMS <= appliedReserveMS {
			break
		}
		if attempt == 2 {
			return fenceAndTerminate(CodeTimedOut)
		}
		reserveMS = elapsedMS + 1
	}
	if armedMS <= 0 {
		return fenceAndTerminate(CodeTimedOut)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fenceAndTerminate(CodeOf(err))
	}

	execArgs := compiled.BindArgs()
	if len(execArgs) >= 2 {
		// Read at most limit+1 rows from MySQL so has_more reflects actual
		// extra rows while ScanRows returns at most q.Limit rows.
		execArgs[len(execArgs)-2] = q.Limit + 1
	}
	rowSource, err := sess.Query(attemptCtx, compiled.SQLTemplate(), execArgs)
	if err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		return fenceAndTerminate(code)
	}
	result, scanErr := ScanRows(attemptCtx, budget, x.Now, rowSource, compiled.Columns(), q.Limit, x.limits().MaxLimit)
	if scanErr != nil {
		// B2 retains the underlying rows-driver error classification so a
		// Rows.Next timeout or I/O failure still enters the termination
		// state machine instead of being hidden as SOURCE_UNAVAILABLE.
		errForClass := scanErr
		if rowSource != nil {
			if rerr := rowSource.Err(); rerr != nil {
				errForClass = rerr
			}
		}
		code := classifyRuntimeError(attemptCtx, budget, x.now(), errForClass)
		return fenceAndTerminate(code)
	}
	// Clean scan completion: release MySQL rows/tx/connection capacity now.
	// Release only returns nil after a truly clean finish; any cleanup
	// uncertainty fences the transport, retains the permit and enters the
	// durable termination/observer/quarantine path.
	if err := x.finishClean(sess); err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		if !code.Valid() || code == CodeInvalidArguments {
			code = CodeSourceUnavailable
		}
		outcome := x.handleTermination(endpoint, sess, thread, req.QueryID, code)
		if outcome.Confirmed {
			x.releaseHolder(sess)
		}
		return failAfterTermination(code, outcome)
	}

	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	if err := x.ticketActive(attemptCtx, ticket); err != nil {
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
	if err := x.PreReturnVerifier.VerifyBeforeReturn(attemptCtx, verifyReq); err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		if code == CodeSourceUnavailable {
			code = portErrorCode(err, CodePermissionDenied)
		}
		return fail(code)
	}

	encoded, err := x.encoder().EncodeQueryResultContext(
		attemptCtx, budget, x.Now, req.RequestID, req.QueryID, req.Catalog.Version, compiled.Columns(), result)
	if err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		return fail(code)
	}
	status, ok := rpcPayloadStatus(encoded)
	if !ok {
		return fail(CodeOutputEncodingError)
	}
	// Last trusted revocation/permission check before the finalizer commit;
	// failure here discards the encoded buffer entirely.
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	if err := x.ticketActive(attemptCtx, ticket); err != nil {
		return fail(portErrorCode(err, CodePermissionDenied))
	}
	if err := x.PreReturnVerifier.VerifyBeforeReturn(attemptCtx, verifyReq); err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		if code == CodeSourceUnavailable {
			code = portErrorCode(err, CodePermissionDenied)
		}
		return fail(code)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return fail(CodeOf(err))
	}
	if err := completeTicket(ticket, status); err != nil {
		return nil, err
	}
	// Post-commit last-moment deadline/context check before release; bytes
	// are dropped if the shared deadline or context expired in the meantime.
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return nil, codeError(CodeOf(err))
	}
	return &ExecutionResult{
		QueryID:  req.QueryID,
		Status:   status,
		RPCBytes: encoded,
	}, nil
}

// ticketActive re-validates the admission ticket; any error denies.
func (x *Executor) ticketActive(ctx context.Context, ticket AdmissionTicket) error {
	if err := ticket.Active(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return codeError(CodeTimedOut)
		}
		return codeError(CodeCanceled)
	}
	return nil
}

// preDispatch rechecks budget and ticket immediately before sending SQL.
// Every budget check reads the real current clock; a stale caller-supplied
// timestamp is never reused across a blocking port call.
func (x *Executor) preDispatch(ctx context.Context, budget AttemptBudget, ticket AdmissionTicket) error {
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return err
	}
	if err := x.ticketActive(ctx, ticket); err != nil {
		return err
	}
	if err := budget.CheckContext(ctx, x.now()); err != nil {
		return err
	}
	return nil
}

// finishClean releases a cleanly completed session; if the session supports
// permit release it uses Release (clean idle return/close), otherwise Close.
func (x *Executor) finishClean(sess ExecSession) error {
	if rel, ok := sess.(permitReleaser); ok {
		return rel.Release()
	}
	return sess.Close()
}

// releaseHolder releases session capacity after durable confirmed
// termination. Confirmed sessions release through ReleaseConfirmed; if a
// session lacks that, Release/Close is attempted only because confirmation
// already succeeded at the trusted lease port.
func (x *Executor) releaseHolder(sess ExecSession) {
	if rel, ok := sess.(confirmedReleaser); ok {
		_ = rel.ReleaseConfirmed()
		return
	}
	if rel, ok := sess.(permitReleaser); ok {
		_ = rel.Release()
		return
	}
	_ = sess.Close()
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

// usableSession rejects typed nils before any method call on a trusted port.
func usableSession(sess ExecSession) bool {
	if sess == nil {
		return false
	}
	v := reflect.ValueOf(sess)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return !v.IsNil()
	default:
		return true
	}
}

// handleTermination runs the durable termination state machine: mark
// terminating, observe the owned server thread from outside, confirm only on
// positive inactive evidence, and finalize. Every control-plane error is
// retained (never swallowed): any uncertainty attempts a bounded quarantine
// and leaves capacity held; nothing may release capacity unless Confirmed is
// true. Each phase uses an independent short (<=1s) context that never
// extends the query budget.
func (x *Executor) handleTermination(
	endpoint SourceEndpoint,
	holder ExecSession,
	thread ThreadIdentity,
	queryID string,
	cause Code,
) TerminationOutcome {
	out := TerminationOutcome{Cause: cause}
	if !usableSession(holder) {
		holder = nil
	}
	// Bind observer evidence to the actual execution holder before fencing.
	// An inactive thread alone cannot prove an unknown holder terminated.
	bound := holder != nil && thread.ConnectionID > 0 &&
		thread.SourceGeneration > 0 && thread.SourceGeneration == endpoint.Generation
	if holder != nil {
		bound = bound && holder.ConnectionID() == thread.ConnectionID
		if err := holder.Close(); err != nil {
			bound = false
		}
	}
	short, cancel := shortContext()
	defer cancel()
	// 1. MarkTerminating.
	if err := x.Leases.MarkTerminating(short, queryID); err != nil {
		out.Failed = true
		x.alert(queryID, CodeAuditUnavailable)
		x.quarantine(queryID, cause, &out)
		return out
	}
	out.Marked = true
	if !bound {
		// No successfully fenced holder bound to this thread/generation:
		// independent inactivity cannot establish termination of this lease.
		// Retain capacity through quarantine and alert.
		out.Failed = true
		x.alert(queryID, CodeSourceUnavailable)
		x.quarantine(queryID, cause, &out)
		return out
	}
	// 2. Observe from an independent bounded connection.
	observed, obsErr := x.Termination.Observe(short, endpoint, thread)
	if obsErr != nil {
		out.Failed = true
		x.alert(queryID, CodeSourceUnavailable)
		x.quarantine(queryID, cause, &out)
		return out
	}
	out.Observed = true
	out.Inactive = !observed
	if observed {
		// Still active: not terminated; retain capacity and quarantine.
		x.quarantine(queryID, cause, &out)
		return out
	}
	// 3. Confirm via CAS with positive inactivity evidence.
	evidence := TerminationEvidence{
		QueryID:          queryID,
		ConnectionID:     thread.ConnectionID,
		SourceGeneration: thread.SourceGeneration,
		ObservedInactive: true,
	}
	if err := x.Leases.ConfirmTerminated(short, queryID, evidence); err != nil {
		out.Failed = true
		x.alert(queryID, CodeAuditUnavailable)
		x.quarantine(queryID, cause, &out)
		return out
	}
	out.Confirmed = true
	return out
}

// quarantine attempts a bounded quarantine write and records its outcome.
// Failure to quarantine still retains capacity and emits a fixed-code alert.
func (x *Executor) quarantine(queryID string, cause Code, out *TerminationOutcome) {
	short, cancel := shortContext()
	defer cancel()
	if err := x.Leases.Quarantine(short, queryID, string(cause)); err != nil {
		out.Failed = true
		x.alert(queryID, CodeAuditUnavailable)
		return
	}
	out.Quarantined = true
}

func (x *Executor) alert(queryID string, code Code) {
	if x.Alerts == nil {
		return
	}
	short, cancel := shortContext()
	defer cancel()
	x.Alerts.Alert(short, queryID, code)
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
