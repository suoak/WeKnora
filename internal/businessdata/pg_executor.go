package businessdata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

// PGExecutor orchestrates the controlled business query path with the PG
// control plane (rev1.1). It takes a sealed VerifiedInvocation, persists the
// attempt via BeginAttempt, performs the pure in-memory decode/compile, runs
// one AdmitExecution transaction, opens a bounded MySQL session, marks intent
// before dispatch (never claiming actual SQL start), executes EXPLAIN/SELECT
// under the strict shared budget, and commits terminal audit+outbox+lease via
// the single Finalize transaction. It holds no caller identity.
type PGExecutor struct {
	Control  *PGBeginAdmission
	Early    EarlyVerifier // optional, non-authoritative
	Observer PGThreadObserver
	Sources  SourceConfigProvider
	Secrets  SecretProvider
	Sessions SessionProvider
	Alerts   AlertSink
	Encoder  *Encoder
	Limits   QueryLimits
	Now      NowFunc
}

// PGExecuteRequest is the trusted facade input. Inv is sealed by the server
// identity assembly before Execute is called. Attempt may be zero; Execute
// then calls BeginAttempt itself before any parameter/query validation so the
// authenticated attempt is durably persisted as started first.
type PGExecuteRequest struct {
	Attempt   AttemptHandle
	Inv       *VerifiedInvocation
	RequestID RequestID
	RawQuery  []byte
	Catalog   Catalog
	Grant     VerifiedGrant
}

// PGExecuteResult mirrors ExecutionResult for the PG-backed path.
type PGExecuteResult struct {
	QueryID  string
	Status   string
	RPCBytes []byte
}

func (x *PGExecutor) now() time.Time {
	if x != nil && x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

func (x *PGExecutor) limits() QueryLimits { return normalizeQueryLimits(x.Limits) }

func (x *PGExecutor) encoder() *Encoder {
	if x != nil && x.Encoder != nil {
		return x.Encoder
	}
	return NewEncoder(MaxRPCBytes)
}

// Execute runs one controlled PG-backed business query. It returns frozen RPC
// bytes only after the single Finalize transaction commits. Any failure
// discards all buffered output and returns a fixed error code.
func (x *PGExecutor) Execute(ctx context.Context, req PGExecuteRequest) (*PGExecuteResult, error) {
	if x == nil || x.Control == nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Inv == nil || !validQueryID(req.Inv.QueryID()) {
		return nil, codeError(CodeInvalidArguments)
	}
	if req.Attempt.inv != nil && (req.Inv.QueryID() != req.Attempt.inv.QueryID() ||
		req.Inv.UserID() != req.Attempt.inv.UserID() || req.Inv.KeyID() != req.Attempt.inv.KeyID()) {
		return nil, codeError(CodeInvalidArguments)
	}
	inv := req.Inv
	earlyFailure := func(code Code) (*PGExecuteResult, error) {
		if req.Attempt.inv == nil {
			return nil, codeError(code)
		}
		finalized, err := x.Control.Finalize(ctx, req.Attempt, nil, FinalizationCandidate{
			Code: code, Stage: StageEncoded, RequestID: req.RequestID, Disposition: LeaseDispositionTerminal,
		})
		if err != nil {
			return nil, fixedPublicError(err, code)
		}
		if finalized.Code.Valid() {
			code = finalized.Code
		}
		return nil, &Error{Code: code, QueryID: inv.QueryID()}
	}
	if inv.ToolName() != ToolQueryBusinessData {
		return earlyFailure(CodeInvalidArguments)
	}
	start := x.now()
	budget := NewAttemptBudget(start, DefaultQueryTimeoutSeconds)
	if dl := inv.AbsoluteDeadline(); !dl.IsZero() {
		budget.Total = dl.Sub(start)
		if budget.Total <= 0 {
			return earlyFailure(CodeTimedOut)
		}
	}
	if err := budget.CheckContext(ctx, start); err != nil {
		return earlyFailure(CodeOf(err))
	}
	remaining := budget.Remaining(x.now())
	if remaining <= 0 {
		return earlyFailure(CodeTimedOut)
	}
	if remaining > MaxAttemptTotal {
		remaining = MaxAttemptTotal
	}
	attemptCtx, cancelAttempt := context.WithDeadline(ctx, x.now().Add(remaining))
	defer cancelAttempt()

	// BeginAttempt is executor-owned when the caller did not supply one, and
	// always runs BEFORE any parameter/query validation (RequestID, raw query,
	// catalog, sources/secrets). Only the authenticated sealed invocation is
	// validated enough to persist. If BeginAttempt fails, zero SQL is sent and
	// no persisted audit is claimed.
	attemptHandle := req.Attempt
	if attemptHandle.inv == nil {
		started, berr := x.Control.BeginAttempt(attemptCtx, inv)
		if berr != nil {
			return nil, fixedPublicError(berr, CodeAuditUnavailable)
		}
		attemptHandle = started
	}
	// Candidate state for Finalize.
	cand := FinalizationCandidate{RequestID: req.RequestID, Disposition: LeaseDispositionQuarantined}
	var lease *LeaseHandle
	var compiled *CompiledQuery
	var snapshot AuthoritySnapshot

	// Parameter/route validation happens after the authenticated attempt is
	// durably persisted as started; failures finalize terminal denial.
	if _, perr := ParseRequestID([]byte(idJSON(req.RequestID))); perr != nil {
		cand.Code = CodeInvalidArguments
		cand.Stage = StageStarted
		if _, ferr := x.Control.Finalize(ctx, attemptHandle, nil, cand); ferr != nil {
			return nil, fixedPublicError(ferr, CodeInvalidArguments)
		}
		return nil, codeError(CodeInvalidArguments)
	}
	if x.Sources == nil || x.Secrets == nil || x.Sessions == nil || x.Observer == nil {
		cand.Code = CodeSourceUnavailable
		cand.Stage = StageStarted
		if _, ferr := x.Control.Finalize(ctx, attemptHandle, nil, cand); ferr != nil {
			return nil, fixedPublicError(ferr, CodeSourceUnavailable)
		}
		return nil, codeError(CodeSourceUnavailable)
	}

	// finalize failure: terminal fixed error, no bytes.
	failFinalize := func(code Code) (*PGExecuteResult, error) {
		if code == CodeAuditUnavailable {
			// AUDIT_UNAVAILABLE must never persist a terminal audit row;
			// leave started/executing for interrupted recovery.
			return nil, codeError(CodeAuditUnavailable)
		}
		cand.Code = code
		if cand.Stage == "" {
			cand.Stage = StageStarted
		}
		if lease != nil && cand.Dispatched {
			// SQL may have been sent; disposition stays quarantined unless the
			// dispatch was durably terminated via evidence (not here).
			cand.Disposition = LeaseDispositionQuarantined
		} else {
			cand.Disposition = LeaseDispositionTerminal
		}
		finalized, ferr := x.Control.Finalize(ctx, attemptHandle, lease, cand)
		if ferr != nil {
			return nil, fixedPublicError(ferr, code)
		}
		if finalized.Code.Valid() {
			code = finalized.Code
		}
		return nil, &Error{Code: code, QueryID: inv.QueryID()}
	}
	// finalize success path (candidate success) -> bytes only after commit.
	commitSuccess := func(rpcBytes []byte, meta ResultMeta) (*PGExecuteResult, error) {
		cand.Code = ""
		cand.CandidateRPC = rpcBytes
		cand.ResultMeta = meta
		cand.Stage = StageEncoded
		cand.Disposition = LeaseDispositionTerminal
		res, ferr := x.Control.Finalize(ctx, attemptHandle, lease, cand)
		if ferr != nil {
			return nil, fixedPublicError(ferr, CodeCoordinatorUnavailable)
		}
		if res.Code != "" {
			// Revalidation revoked/denied: Finalize chose the final fixed code.
			return nil, &Error{Code: res.Code, QueryID: inv.QueryID()}
		}
		if len(res.RPCBytes) == 0 {
			return nil, codeError(CodeOutputEncodingError)
		}
		status, ok := rpcPayloadStatus(res.RPCBytes)
		if !ok {
			return nil, codeError(CodeOutputEncodingError)
		}
		return &PGExecuteResult{QueryID: inv.QueryID(), Status: status, RPCBytes: res.RPCBytes}, nil
	}

	// 1. Pure in-memory decode/compile; failures flow to Finalize as terminal.
	cand.Stage = StageStarted
	q, err := DecodeQuery(req.RawQuery, req.Catalog, x.limits())
	if err != nil {
		return failFinalize(CodeOf(err))
	}
	if err := AuthorizeQueryWithLimits(q, req.Catalog, req.Grant, x.limits()); err != nil {
		cand.Stage = StageCompile
		return failFinalize(CodeOf(err))
	}
	compiled, err = Compile(q, req.Catalog, req.Grant, x.limits())
	if err != nil {
		cand.Stage = StageCompile
		return failFinalize(CodeOf(err))
	}
	snapshot = compiled.Snapshot()
	cand.Snapshot = snapshot
	cand.TableID = compiled.TableID()
	cand.References = compiled.References()
	cand.SQLTemplate = compiled.SQLTemplate()
	cand.Stage = StageCompile

	// 2. AdmitExecution: one bounded READ COMMITTED admission transaction.
	admitInput := AdmissionInput{
		SourceID: snapshot.SourceID, TableID: compiled.TableID(),
		CatalogVersion: snapshot.CatalogVersion, SourceVersion: snapshot.SourceVersion,
		GrantVersion: snapshot.GrantVersion, PolicyVersion: 0, // ignored; authoritative policy read in tx
		References: compiled.References(),
	}
	cand.Stage = StageAdmitted
	admitted, err := x.Control.AdmitExecution(attemptCtx, attemptHandle, admitInput)
	if err != nil {
		code := portErrorCode(err, CodeCoordinatorUnavailable)
		if !code.Valid() {
			code = CodeCoordinatorUnavailable
		}
		if code == CodeInvalidArguments {
			code = CodeCoordinatorUnavailable
		}
		return failFinalize(code)
	}
	if !admitted.valid() {
		return failFinalize(CodeCoordinatorUnavailable)
	}
	lease = &admitted
	cand.Disposition = LeaseDispositionQuarantined
	cand.ParameterMeta = redactedParameterMeta(compiled)

	// 3. Resolve endpoint/secret and open a bounded session.
	endpoint, err := x.Sources.ApprovedSource(attemptCtx, snapshot.SourceID)
	if err != nil || endpoint.SourceID != snapshot.SourceID ||
		endpoint.Generation != snapshot.SourceVersion || !validateTLSModeForLoopback(endpoint) {
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, nil, nil, CodeSourceUnavailable)
	}
	secret, err := x.Secrets.Resolve(attemptCtx, snapshot.SourceID, endpoint.Generation)
	if err != nil || secret.Username == "" || secret.Generation != endpoint.Generation {
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, nil, nil, CodeSourceUnavailable)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return failFinalize(CodeOf(err))
	}
	// Optional non-authoritative early check; never commits terminal state.
	if x.Early != nil {
		if eerr := x.Early.VerifyEarly(attemptCtx, attemptHandle, *lease, admitInput); eerr != nil {
			code := portErrorCode(eerr, CodePermissionDenied)
			if !code.Valid() || code == CodeInvalidArguments {
				code = CodePermissionDenied
			}
			cand.Disposition = LeaseDispositionTerminal // pre-dispatch rejection
			return failFinalize(code)
		}
	}
	serverMS, err := budget.ServerTimeoutMillis(x.now())
	if err != nil || serverMS <= 0 || serverMS > MaxServerTimeoutMS {
		return failFinalize(CodeTimedOut)
	}
	// Verify the lease is still dispatchable before opening SQL.
	if err := x.Control.CheckDispatch(attemptCtx, *lease); err != nil {
		cand.Disposition = LeaseDispositionTerminal // nothing sent yet
		return failFinalize(portErrorCode(err, CodePermissionDenied))
	}
	openResult, err := x.Sessions.Open(attemptCtx, endpoint, secret, serverMS)
	if err != nil {
		var soe *SessionOpenError
		if errors.As(err, &soe) && soe.TrustedNotDispatched() {
			cand.Disposition = LeaseDispositionTerminal
			code := portErrorCode(soe, CodeSourceUnavailable)
			if soe.Code == CodeCanceled || soe.Code == CodeTimedOut {
				code = soe.Code
			}
			return failFinalize(code)
		}
		var holder ExecSession
		var thread ThreadIdentity
		code := CodeSourceUnavailable
		if errors.As(err, &soe) && soe != nil {
			holder = soe.Holder
			thread = soe.Thread
			if soe.Code.Valid() {
				code = soe.Code
			}
		}
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, holder, &thread, code)
	}
	sess := openResult
	thread := ThreadIdentity{SourceGeneration: endpoint.Generation}
	if usableSession(sess) {
		thread.ConnectionID = sess.ConnectionID()
		if ident, ok := sess.(ExecutionServerIdentity); ok {
			thread.ServerUUID = ident.ExecutionServerUUID()
		}
	}
	if thread.ConnectionID <= 0 {
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, &thread, CodeSourceUnavailable)
	}

	// Require the execution connection's actual server UUID to match the
	// authoritative PG source row before any dispatch. Missing identity or a
	// split-backend mismatch quarantines conservatively and retains quota.
	serverUUID := x.serverUUIDFor(attemptCtx, snapshot.SourceID)
	if serverUUID == "" || thread.ServerUUID == "" || thread.ServerUUID != serverUUID {
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, &thread, CodeSourceUnavailable)
	}
	// Bind the actual execution (server UUID, thread ID) pair into the lease
	// before any dispatch; the observer's later observation must match it.
	bound, berr := x.Control.BindThreadIdentity(attemptCtx, *lease, snapshot.SourceID,
		endpoint.Generation, thread.ServerUUID, thread.ConnectionID)
	if berr != nil {
		return x.terminateAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, &thread, portErrorCode(berr, CodePermissionDenied))
	}
	*lease = bound
	// A session without send evidence cannot execute business SELECT. Check
	// capability before preflight/intent so refusal cannot dispatch SQL.
	arming, ok := sess.(SQLDispatchArming)
	if !ok {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeSourceUnavailable)
	}

	// 4. EXPLAIN preflight.
	explainSQL := compiled.ExplainTemplate()
	if err := verifyReadOnlyExplainSQL(explainSQL); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, codeOfOr(err, CodePermissionDenied))
	}
	plan, err := sess.Explain(attemptCtx, explainSQL, compiled.BindArgs())
	if err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, classifyRuntimeError(attemptCtx, budget, x.now(), err))
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeOf(err))
	}
	if _, err := ValidateExplainPlan(plan, 1+len(q.Joins), len(q.Aggregates) > 0); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeQueryBudgetExceeded)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeOf(err))
	}
	// Recheck dispatch and arm the timeout, revalidating the lease handle each
	// time; every handle returned by a mutation is threaded forward.
	if err := x.Control.CheckDispatch(attemptCtx, *lease); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, portErrorCode(err, CodePermissionDenied))
	}
	// Conservative effective budget: reserve a bounded dispatch allowance out
	// of MAX_EXECUTION_TIME so the final blocking CheckDispatch RTT can
	// complete while the armed value remains <= the remaining attempt budget.
	// Re-arms only tighten (never widen) the armed millisecond value; a
	// blocking check that costs more than the reserve raises the reserve by
	// the observed overshoot and re-arms, and after three passes the exec
	// still refuses with zero SQL and an intact 200ms minimum window.
	const dispatchReserveMS = 50
	minStartMS := int(MinRemainingToStart / time.Millisecond)
	reserveMS := dispatchReserveMS
	armedMS := 0
	for attempt := 0; attempt < 3; attempt++ {
		remainingMS, err := budget.ServerTimeoutMillis(x.now())
		if err != nil || remainingMS < 1 {
			return x.fenceAndFail(
				attemptCtx, attemptHandle, lease, &cand,
				endpoint, sess, thread, CodeTimedOut)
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
			return x.fenceAndFail(
				attemptCtx, attemptHandle, lease, &cand,
				endpoint, sess, thread, classifyRuntimeError(attemptCtx, budget, x.now(), err))
		}
		armedMS = effectiveMS
		if err := x.Control.CheckDispatch(attemptCtx, *lease); err != nil {
			return x.fenceAndFail(
				attemptCtx, attemptHandle, lease, &cand,
				endpoint, sess, thread, portErrorCode(err, CodePermissionDenied))
		}
		afterMS, err := budget.ServerTimeoutMillis(x.now())
		if err != nil || afterMS < 1 {
			return x.fenceAndFail(
				attemptCtx, attemptHandle, lease, &cand,
				endpoint, sess, thread, CodeTimedOut)
		}
		// Safe when the blocking CheckDispatch cost no more than the applied
		// reserve: afterMS remains >= armedMS. A costly check raises the
		// reserve by the observed overshoot and re-arms (never widening the
		// armed value); there is no zero-elapsed-time requirement because a
		// real clock always advances.
		elapsedMS := remainingMS - afterMS
		if elapsedMS <= appliedReserveMS {
			break
		}
		if attempt == 2 {
			return x.fenceAndFail(
				attemptCtx, attemptHandle, lease, &cand,
				endpoint, sess, thread, CodeTimedOut)
		}
		reserveMS = elapsedMS + 1
	}
	if armedMS <= 0 {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeTimedOut)
	}
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeOf(err))
	}

	// 5. MarkDispatchIntent after the dispatch gate, before business SELECT.
	// This records intent/possibly_sent, never sql_started_at.
	nextLease, err := x.Control.MarkDispatchIntent(attemptCtx, *lease)
	if err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, portErrorCode(err, CodePermissionDenied))
	}
	*lease = nextLease
	cand.Dispatched = true
	cand.Stage = StageDispatched

	// 6. Execute business SELECT. Only a receipt issued by the trusted MySQL
	// session adapter at its actual send point may record sql_started_at.
	execArgs := compiled.BindArgs()
	if len(execArgs) >= 2 {
		execArgs[len(execArgs)-2] = q.Limit + 1
	}
	binding, berr := x.Control.NewSQLLaunchBinding(*lease)
	if berr != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, portErrorCode(berr, CodePermissionDenied))
	}
	var adapterReceipt SQLDispatchReceipt
	arming.ArmBusinessSQLDispatch(binding, func(r SQLDispatchReceipt) {
		adapterReceipt = r
	})
	rowSource, err := sess.Query(attemptCtx, compiled.SQLTemplate(), execArgs)
	if err != nil {
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, classifyRuntimeError(attemptCtx, budget, x.now(), err))
	}
	if !adapterReceipt.issued || adapterReceipt.queryID != binding.queryID {
		// No adapter-issued proof of the business SELECT send point: do not
		// record sql_started_at and fail closed before reading rows.
		if rowSource != nil {
			_ = rowSource.Close()
		}
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, CodeOutputEncodingError)
	}
	if next, perr := x.Control.RecordBusinessSQLStarted(attemptCtx, *lease, adapterReceipt); perr == nil {
		*lease = next
	} else {
		if rowSource != nil {
			_ = rowSource.Close()
		}
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, portErrorCode(perr, CodePermissionDenied))
	}
	result, scanErr := ScanRows(attemptCtx, budget, x.Now, rowSource, compiled.Columns(), q.Limit, x.limits().MaxLimit)
	if scanErr != nil {
		errForClass := scanErr
		if rowSource != nil {
			if rerr := rowSource.Err(); rerr != nil {
				errForClass = rerr
			}
		}
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, classifyRuntimeError(attemptCtx, budget, x.now(), errForClass))
	}

	// Clean scan completion: release MySQL physical capacity now.
	if err := finishCleanSession(sess); err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		if !code.Valid() || code == CodeInvalidArguments {
			code = CodeSourceUnavailable
		}
		return x.fenceAndFail(
			attemptCtx, attemptHandle, lease, &cand,
			endpoint, sess, thread, code)
	}

	// 7. Encode candidate success RPC (bounded, pure in-memory).
	encoded, err := x.encoder().EncodeQueryResultContext(
		attemptCtx, budget, x.Now, req.RequestID, inv.QueryID(), req.Catalog.Version, compiled.Columns(), result)
	if err != nil {
		code := classifyRuntimeError(attemptCtx, budget, x.now(), err)
		return failFinalize(code)
	}
	if _, ok := rpcPayloadStatus(encoded); !ok {
		return failFinalize(CodeOutputEncodingError)
	}
	meta, err := payloadResultMeta(encoded, result)
	if err != nil {
		return failFinalize(CodeOutputEncodingError)
	}
	cand.ResultMeta = meta
	cand.Disposition = LeaseDispositionTerminal
	cand.CleanFinish = true
	// The clean finish has already released the physical MySQL connection;
	// the PG lease will be terminalized atomically with audit+outbox.
	return commitSuccess(encoded, meta)
}

func codeOfOr(err error, fallback Code) Code {
	if err == nil {
		return fallback
	}
	if c := CodeOf(err); c.Valid() && c != CodeInvalidArguments {
		return c
	}
	return fallback
}

func failurePublicError(err error, fallback Code) error {
	if err == nil {
		return codeError(fallback)
	}
	var e *Error
	if errors.As(err, &e) && e.Code.Valid() && e.Code != CodeInvalidArguments {
		return &Error{Code: e.Code, QueryID: e.QueryID}
	}
	var u *CommitUncertainError
	if errors.As(err, &u) {
		return &Error{Code: CodeCoordinatorUnavailable, QueryID: u.QueryID()}
	}
	return codeError(fallback)
}

// redactedParameterMeta derives ordered positions for each bound parameter
// with all business values classified [REDACTED]; only control limit/offset
// positions are allowed to retain their classification.
func redactedParameterMeta(compiled *CompiledQuery) []RedactedParameter {
	args := compiled.BindArgs()
	meta := make([]RedactedParameter, 0, len(args))
	for i := range args {
		class := "business_value"
		typ := "redacted"
		if i >= len(args)-2 {
			class = "control"
			typ = "integer"
		}
		meta = append(meta, RedactedParameter{Position: i + 1, Type: typ, Classification: class})
	}
	return meta
}

// payloadResultMeta extracts returned/observed rows and result bytes from the
// encoded success/truncated payload for persistence.
func payloadResultMeta(encoded []byte, result QueryResult) (ResultMeta, error) {
	env, payload, err := parseRPCEnvelope(encoded)
	if err != nil {
		return ResultMeta{}, err
	}
	_ = env
	var m ResultMeta
	m.ResultBytes = int64(len(encoded))
	if v, ok := payload["row_count"]; ok {
		m.ReturnedRows = jsonInt(v)
	}
	if v, ok := payload["observed_rows"]; ok {
		m.ObservedRows = jsonInt(v)
	}
	if v, ok := payload["truncated"].(bool); ok {
		m.Truncated = v
	}
	if v, ok := payload["truncation_reason"].(string); ok {
		m.TruncationReason = v
	}
	if m.ObservedRows < int64(len(result.Rows)) {
		m.ObservedRows = int64(len(result.Rows))
	}
	return m, nil
}

func parseRPCEnvelope(encoded []byte) (map[string]any, map[string]any, error) {
	var root map[string]any
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, nil, err
	}
	content, ok := root["result"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("missing result")
	}
	items, ok := content["content"].([]any)
	if !ok || len(items) != 1 {
		return nil, nil, errors.New("missing content")
	}
	text, ok := items[0].(map[string]any)["text"].(string)
	if !ok {
		return nil, nil, errors.New("missing text")
	}
	var payload map[string]any
	d2 := json.NewDecoder(strings.NewReader(text))
	d2.UseNumber()
	if err := d2.Decode(&payload); err != nil {
		return nil, nil, err
	}
	return root, payload, nil
}

func jsonInt(v any) int64 {
	switch n := v.(type) {
	case json.Number:
		i, _ := n.Int64()
		return i
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// terminateAndFail is used when a bounded session exists (or not) but no
// business SQL was dispatched. It fences/terminates when a holder exists, then
// finalizes the fixed code with a safe disposition.
func (x *PGExecutor) terminateAndFail(
	ctx context.Context,
	attempt AttemptHandle,
	lease *LeaseHandle,
	cand *FinalizationCandidate,
	endpoint SourceEndpoint,
	holder ExecSession,
	thread *ThreadIdentity,
	code Code,
) (*PGExecuteResult, error) {
	terminal := false
	if lease != nil && lease.valid() {
		if usableSession(holder) && thread != nil {
			terminal = x.driveTermination(ctx, lease, cand, endpoint, holder, *thread)
		} else {
			// No usable holder/thread (including typed-nil ExecSession) can be
			// fenced; quarantine conservatively and retain quota.
			x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		}
	}
	cand.Code = code
	cand.Stage = stageOr(cand.Stage, StageAdmitted)
	if !terminal {
		cand.Disposition = LeaseDispositionQuarantined
	} else {
		cand.Disposition = LeaseDispositionTerminal
	}
	res, ferr := x.Control.Finalize(ctx, attempt, lease, *cand)
	if ferr != nil {
		return nil, failurePublicError(ferr, code)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: attempt.QueryID()}
	}
	return nil, codeError(code)
}

// fenceAndFail is used after SQL may have been sent. It runs the termination
// state machine (MarkTerminating, real termination evidence, Confirm, or
// Quarantine if not confirmed), then finalizes with the fixed code.
func (x *PGExecutor) fenceAndFail(
	ctx context.Context,
	attempt AttemptHandle,
	lease *LeaseHandle,
	cand *FinalizationCandidate,
	endpoint SourceEndpoint,
	sess ExecSession,
	thread ThreadIdentity,
	code Code,
) (*PGExecuteResult, error) {
	cand.Code = code
	cand.Stage = stageOr(cand.Stage, StageDispatched)
	terminal := x.driveTermination(ctx, lease, cand, endpoint, sess, thread)
	if usableSession(sess) {
		if err := sess.Close(); err != nil {
			terminal = false
		}
	}
	if terminal && usableSession(sess) {
		x.releaseConfirmed(sess)
		cand.Disposition = LeaseDispositionTerminal
	} else {
		cand.Disposition = LeaseDispositionQuarantined
	}
	res, ferr := x.Control.Finalize(ctx, attempt, lease, *cand)
	if ferr != nil {
		return nil, failurePublicError(ferr, code)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: attempt.QueryID()}
	}
	return nil, codeError(code)
}

// driveTermination runs the durable termination state machine, updating the
// lease handle via returned CAS handles. It returns true only when the bound
// MySQL thread was proven terminated by real evidence (and confirms it).
func (x *PGExecutor) driveTermination(
	ctx context.Context,
	lease *LeaseHandle,
	cand *FinalizationCandidate,
	endpoint SourceEndpoint,
	holder ExecSession,
	thread ThreadIdentity,
) bool {
	if lease == nil || !lease.valid() || !usableSession(holder) || thread.ConnectionID <= 0 ||
		thread.SourceGeneration <= 0 || thread.SourceGeneration != endpoint.Generation {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	if err := holder.Close(); err != nil {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	next, err := x.Control.MarkTerminating(ctx, *lease, cand.Code)
	if err != nil {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	*lease = next
	obs, obsErr := x.Observer.ObserveThread(ctx, endpoint, thread)
	if obsErr != nil || obs.Active {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	// Build bound evidence. The observer must have observed the exact
	// execution (server UUID, thread ID) pair bound into the lease, and that
	// server must still match the authoritative source record.
	serverUUID := x.serverUUIDFor(ctx, endpoint.SourceID)
	if serverUUID == "" || thread.ServerUUID == "" || thread.ServerUUID != serverUUID ||
		obs.ServerUUID == "" || obs.SourceID != endpoint.SourceID ||
		obs.SourceGeneration != endpoint.Generation || obs.ThreadID != thread.ConnectionID ||
		obs.ServerUUID != thread.ServerUUID || obs.Method != ObserverProcesslist {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	ev := PGTerminationEvidence{
		QueryID: lease.queryID, InstanceID: lease.instance, BootID: lease.boot,
		AttemptToken: lease.token, LeaseRevision: lease.revision,
		SourceID: endpoint.SourceID, SourceGeneration: endpoint.Generation,
		ServerUUID: serverUUID, ThreadID: thread.ConnectionID,
		HolderFenced: true, ObservedInactive: true,
		Method: ObserverProcesslist, ObservedAt: obs.ObservedAt,
	}
	if ev.ObservedAt.IsZero() {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	next, err = x.Control.ConfirmTerminated(ctx, *lease, ev)
	if err != nil {
		x.quarantine(ctx, lease, cand, CodeSourceUnavailable)
		return false
	}
	*lease = next
	cand.EvidenceID = ev.EvidenceID()
	cp := ev
	cand.Evidence = &cp
	return true
}

func (x *PGExecutor) quarantine(ctx context.Context, lease *LeaseHandle, cand *FinalizationCandidate, cause Code) {
	if lease == nil || !lease.valid() {
		return
	}
	if next, err := x.Control.Quarantine(ctx, *lease, cause); err == nil {
		*lease = next
	}
	cand.Disposition = LeaseDispositionQuarantined
	if x.Alerts != nil {
		x.Alerts.Alert(ctx, lease.queryID, cause)
	}
}

// serverUUIDFor reads the approved source's server_uuid from PG; empty means
// identity cannot be verified (fail closed/quarantine).
func (x *PGExecutor) serverUUIDFor(ctx context.Context, sourceID string) string {
	if x.Control == nil || x.Control.pools == nil || x.Control.pools.business == nil {
		return ""
	}
	readCtx, cancel := boundedReadContext(ctx, PGStatementTimeout)
	defer cancel()
	var uuid string
	if err := x.Control.pools.business.QueryRowContext(readCtx,
		`SELECT server_uuid FROM business_data_sources WHERE source_id = $1`, sourceID).
		Scan(&uuid); err != nil {
		return ""
	}
	return uuid
}

func (x *PGExecutor) releaseConfirmed(sess ExecSession) {
	if !usableSession(sess) {
		return
	}
	if rel, ok := sess.(confirmedReleaser); ok {
		_ = rel.ReleaseConfirmed()
	}
}

func finishCleanSession(sess ExecSession) error {
	if !usableSession(sess) {
		return codeError(CodeSourceUnavailable)
	}
	if rel, ok := sess.(permitReleaser); ok {
		return rel.Release()
	}
	return sess.Close()
}

func stageOr(s AttemptStage, fallback AttemptStage) AttemptStage {
	if s == "" {
		return fallback
	}
	return s
}

// fixedPublicError maps any internal/port/commit error to a fixed public error
// with no driver text.
func fixedPublicError(err error, fallback Code) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) && e.Code.Valid() && e.Code != CodeInvalidArguments {
		return &Error{Code: e.Code, QueryID: e.QueryID}
	}
	var u *CommitUncertainError
	if errors.As(err, &u) {
		return &Error{Code: CodeCoordinatorUnavailable, QueryID: u.QueryID()}
	}
	return codeError(fallback)
}

// Keep deterministic ordering of keys in maps derived from fixed references.
var (
	_ = sort.Strings
	_ = sha256.Sum256
	_ = hex.EncodeToString
)
