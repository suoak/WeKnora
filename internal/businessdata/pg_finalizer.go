package businessdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"
)

// errOutboxConflict marks a same-event different-projection conflict detected
// inside Finalize. The transaction rolls back; bounded maintenance then
// persists the conflicting outbox state and alerts.
var errOutboxConflict = errors.New("outbox projection conflict")

// AttemptStage is the fixed stage at which an attempt ended.
type AttemptStage string

const (
	// StageStarted is the stage before decode/validation.
	StageStarted AttemptStage = "started"
	// StageCompile is the pure decode/authorize/compile stage.
	StageCompile AttemptStage = "compile"
	// StageAdmitted is after AdmitExecution committed a lease.
	StageAdmitted AttemptStage = "admitted"
	// StageDispatched is after MarkDispatchIntent committed.
	StageDispatched AttemptStage = "dispatched"
	// StageEncoded is after candidate RPC encoding.
	StageEncoded AttemptStage = "encoded"
)

// ResultMeta carries the bounded numeric result metadata persisted for a
// terminal attempt, only from actual payload construction.
type ResultMeta struct {
	ReturnedRows     int64
	ObservedRows     int64
	ResultBytes      int64
	Truncated        bool
	TruncationReason string
}

// LeaseDisposition is the requested PG lease disposition at finalization.
type LeaseDisposition string

const (
	// LeaseDispositionTerminal requests terminal lease disposition when safe.
	LeaseDispositionTerminal LeaseDisposition = "terminal"
	// LeaseDispositionQuarantined requests quarantined disposition retaining
	// capacity.
	LeaseDispositionQuarantined LeaseDisposition = "quarantined"
)

// FinalizationCandidate is the bounded outcome the executor hands to the
// single Finalize transaction. It never carries client identity; the attempt
// handle supplies the sealed invocation.
type FinalizationCandidate struct {
	Code         Code              // "" candidate success; otherwise the fixed code
	Stage        AttemptStage      // ending stage
	Dispatched   bool              // true only after MarkDispatchIntent committed
	Snapshot     AuthoritySnapshot // owner/source/versions; zero before compile
	TableID      string
	References   []Reference
	CandidateRPC []byte          // complete success RPC candidate only
	FailureRPC   map[Code][]byte // bounded pre-encoded allowlisted failure RPCs
	ResultMeta   ResultMeta
	Disposition  LeaseDisposition
	CleanFinish  bool // true only after finishClean succeeded
	EvidenceID   string
	RequestID    RequestID
	SQLTemplate  string
	// Redacted parameters positions (never values).
	ParameterMeta []RedactedParameter
	SQLStartedAt  *time.Time
	// Evidence present when the bound termination evidence was persisted.
	Evidence *PGTerminationEvidence
	// MetadataHash is the pure in-memory visibility fingerprint for metadata
	// tools (list_data_tables/get_data_table_schema), used by Finalize to
	// require exact visible-set equality. It is never persisted.
	MetadataHash [32]byte
}

// RedactedParameter is one ordered, classified parameter placeholder. Its
// value is never stored.
type RedactedParameter struct {
	Position       int    `json:"position"`
	Type           string `json:"type"`
	Classification string `json:"classification"`
}

// FinalizationToken is opaque proof that one Finalize transaction committed.
type FinalizationToken struct {
	queryID         string
	eventKey        string
	terminalVersion int64
	committedAt     time.Time
}

// FinalizedResult is returned only from a verified committed Finalize.
type FinalizedResult struct {
	Token    FinalizationToken
	Status   string
	Code     Code
	RPCBytes []byte // only after verified commit; nil otherwise
}

// Finalizer is the single-authority terminal transaction port.
type Finalizer interface {
	Finalize(ctx context.Context, attempt AttemptHandle, lease *LeaseHandle,
		cand FinalizationCandidate) (FinalizedResult, error)
}

// EarlyVerifier is an optional early, non-authoritative check. It never
// commits terminal state or authorizes delivery.
type EarlyVerifier interface {
	VerifyEarly(ctx context.Context, attempt AttemptHandle, lease LeaseHandle, in AdmissionInput) error
}

// fixedCodeToAuditStatus is the frozen contract mapping (§3).
func fixedCodeToAuditStatus(code Code) string {
	switch code {
	case "":
		return "succeeded"
	case CodeUnauthenticated, CodeBusinessDataDisabled, CodeBusinessDataUnsupported,
		CodePermissionDenied:
		return "denied"
	case CodeInvalidArguments, CodeSchemaChanged, CodeRelationUnverified,
		CodeMetricUnverified, CodeQueryBudgetExceeded:
		return "invalid"
	case CodeRateLimited:
		return "rate_limited"
	case CodeConcurrencyLimited:
		return "concurrency_limited"
	case CodeCoordinatorUnavailable:
		return "coordinator_unavailable"
	case CodeAuditUnavailable:
		// AUDIT_UNAVAILABLE is never persisted as a terminal audit status; the
		// started/executing row is left for interrupted recovery. Callers must
		// not write a terminal row for this code.
		return ""
	case CodeSourceUnavailable:
		return "source_error"
	case CodeTimedOut:
		return "timed_out"
	case CodeCanceled:
		return "canceled"
	case CodeRevokedBeforeReturn:
		return "revoked_before_return"
	case CodeOutputEncodingError:
		return "output_error"
	default:
		return "denied"
	}
}

// policyGateCode returns the fixed denial code when the current authoritative
// policy row denies this authenticated invocation (disabled business data or
// an isolated entry point without allow_isolated_access).
func policyGateCode(inv *VerifiedInvocation, enabled, allowIsolated bool, originsJSON string) Code {
	if !enabled {
		return CodeBusinessDataDisabled
	}
	if inv != nil && inv.EntryPoint() == EntryPointIsolated && !allowIsolated {
		return CodePermissionDenied
	}
	var origins []string
	if json.Unmarshal([]byte(originsJSON), &origins) != nil || origins == nil ||
		ValidateAssemblyConfig(AssemblyConfig{AllowedOrigins: origins}) != nil {
		return CodeCoordinatorUnavailable
	}
	if inv != nil && !BusinessOriginAllowed(inv.originHeaders, origins) {
		return CodePermissionDenied
	}
	return ""
}

// Finalize performs the single READ COMMITTED terminal transaction. It
// revalidates authorization from current locked rows in the normative lock
// order, chooses the final status and RPC payload, and atomically writes the
// terminal audit row, the unique usage outbox projection and the PG lease
// disposition. COMMIT is the linearization point; bytes are returned only
// after it succeeds. Commit uncertainty returns CommitUncertainError with no
// bytes.
func (a *PGBeginAdmission) Finalize(
	ctx context.Context,
	attempt AttemptHandle,
	lease *LeaseHandle,
	cand FinalizationCandidate,
) (FinalizedResult, error) {
	if a == nil || a.pools == nil {
		return FinalizedResult{}, codeError(CodeCoordinatorUnavailable)
	}
	if !attempt.validFor(a) {
		return FinalizedResult{}, codeError(CodePermissionDenied)
	}
	if cand.Dispatched && (lease == nil || !lease.valid() || lease.instance != a.instance ||
		lease.boot != a.boot || lease.queryID != attempt.QueryID()) {
		return FinalizedResult{}, codeError(CodePermissionDenied)
	}
	if lease != nil && lease.valid() && (lease.instance != a.instance || lease.boot != a.boot ||
		lease.queryID != attempt.QueryID()) {
		return FinalizedResult{}, codeError(CodePermissionDenied)
	}
	inv := attempt.inv
	if cand.Code == CodeAuditUnavailable {
		// AUDIT_UNAVAILABLE means the audit store itself is treated as
		// unwritable: never persist a terminal row or claim audit success.
		// The started/executing record remains for interrupted recovery.
		return FinalizedResult{}, codeError(CodeAuditUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Terminal persistence never inherits request cancellation and never
	// extends the query budget for result delivery: it gets its own bounded
	// <=1s context. A late success candidate is converted to TIMED_OUT.
	ctx = context.WithoutCancel(ctx)
	finalizeDeadline := a.now().Add(PGTxBudgetCap)
	if cand.Code == "" && !a.now().Before(inv.AbsoluteDeadline()) {
		cand.Code = CodeTimedOut
	}
	var result FinalizedResult
	err := a.pools.withBusinessTx(ctx, finalizeDeadline, inv.QueryID(),
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			// Revalidate owner user, key, and (if compiled) source/tables/
			// grants/fields/policy in the normative Finalizer lock order.
			finalCode, finalStatus, rpcBytes, err := a.finalizeDecision(txCtx, tx, inv, lease, cand)
			if err != nil {
				return err
			}
			// Policy version/audit/enabled/isolated flags revalidation (FOR
			// SHARE) happens before the audit row lock per the Finalizer lock
			// order. The authoritative policy row governs finalization: a
			// disabled policy or disallowed isolated entry point converts a
			// would-be success into a fixed denial before commit.
			var policyVersion int64
			var auditRequired, policyEnabled, allowIsolated bool
			var policyOrigins string
			if err := tx.QueryRowContext(txCtx, `
SELECT version, enabled, allow_isolated_access, audit_required, allowed_origins::text FROM business_data_policy
WHERE namespace = $1 FOR SHARE`, PGNamespaceDefault).
				Scan(&policyVersion, &policyEnabled, &allowIsolated, &auditRequired, &policyOrigins); err != nil {
				return classifyPGError(err)
			}
			if !auditRequired {
				return codeError(CodeCoordinatorUnavailable)
			}
			policyDecisionCode := policyGateCode(inv, policyEnabled, allowIsolated, policyOrigins)
			if policyDecisionCode != "" {
				// Current authoritative policy denies this invocation: force the
				// fixed policy denial regardless of candidate outcome, before any
				// audit/outbox/lease write.
				finalCode = policyDecisionCode
				finalStatus = fixedCodeToAuditStatus(finalCode)
				rpcBytes = failureRPC(inv, cand, finalCode)
			}
			// Lock own audit row FOR UPDATE (audit before lease) and confirm
			// it is still non-terminal for this exact event key.
			var startedAt time.Time
			var priorStatus string
			var priorEnded sql.NullTime
			if err := tx.QueryRowContext(txCtx, `
SELECT status, ended_at, started_at FROM business_data_query_logs
WHERE query_id = $1 AND event_key = $2 FOR UPDATE`,
				inv.QueryID(), inv.EventKey()).Scan(&priorStatus, &priorEnded, &startedAt); err != nil {
				return classifyPGError(err)
			}
			if priorEnded.Valid || (priorStatus != "started" && priorStatus != "executing") {
				return codeError(CodeCoordinatorUnavailable)
			}
			// Decide final lease disposition (locks lease row after audit).
			_, leasePhase, leaseTerminal, evidenceID, evidenceJSON, dispErr := a.finalizeLeaseDisposition(
				txCtx, tx, lease, cand, finalStatus)
			if dispErr != nil {
				return dispErr
			}
			// Propagate adapter-recorded sql_started_at from the lease row;
			// the executor never supplies a synthesized timestamp.
			var leaseSQLStarted sql.NullTime
			if lease != nil && lease.valid() {
				if err := tx.QueryRowContext(txCtx, `
SELECT sql_started_at FROM business_data_query_leases WHERE query_id = $1`,
					inv.QueryID()).Scan(&leaseSQLStarted); err != nil {
					return classifyPGError(err)
				}
			}

			endedAt := a.now()
			var tableIDsJSON string
			if cand.TableID != "" {
				buf, _ := json.Marshal([]string{cand.TableID})
				tableIDsJSON = string(buf)
			} else {
				tableIDsJSON = "[]"
			}
			paramJSON := "[]"
			if len(cand.ParameterMeta) > 0 {
				buf, _ := json.Marshal(cand.ParameterMeta)
				paramJSON = string(buf)
			}
			sqlTemplate := cand.SQLTemplate
			if finalCode != "" {
				// Keep the compiled template only if business SQL was
				// actually dispatched; validation/denial stages have no
				// executable SQL template.
				if !cand.Dispatched {
					sqlTemplate = ""
				}
			}
			var sqlStartedAt any
			if leaseSQLStarted.Valid {
				sqlStartedAt = leaseSQLStarted.Time
			}
			var sourceID any
			if cand.Snapshot.SourceID != "" {
				sourceID = cand.Snapshot.SourceID
			}
			var rejectionReason string
			if finalStatus == "denied" || finalStatus == "invalid" ||
				finalStatus == "rate_limited" || finalStatus == "concurrency_limited" ||
				finalStatus == "revoked_before_return" {
				rejectionReason = finalStatus
			}
			// Write terminal audit row exactly once; a concurrent/second
			// Finalize must not proceed after another commit.
			updateRes, err := tx.ExecContext(txCtx, `
UPDATE business_data_query_logs SET
  status = $2, phase = $2, error_code = $3, rejection_reason = $19,
  source_id = $4, table_ids = $5::jsonb,
  schema_version = $6, catalog_version = $6, source_version = $7,
  grant_version = $8,
  sql_template = $9, parameters_redacted = $10::jsonb,
  query_fingerprint = $11,
  sql_started_at = $12, ended_at = $13,
  duration_ms = GREATEST(0, FLOOR(EXTRACT(EPOCH FROM ($20::timestamptz - started_at)) * 1000))::bigint,
  returned_rows = $14, observed_rows = $15,
  result_bytes = $16, truncated = $17, truncation_reason = $18,
  terminal_version = terminal_version + 1
WHERE query_id = $1 AND ended_at IS NULL`,
				inv.QueryID(), finalStatus, string(finalCode), sourceID, tableIDsJSON,
				cand.Snapshot.CatalogVersion, cand.Snapshot.SourceVersion,
				cand.Snapshot.GrantVersion,
				sqlTemplate, paramJSON, queryFingerprint(sqlTemplate),
				sqlStartedAt, endedAt,
				cand.ResultMeta.ReturnedRows, cand.ResultMeta.ObservedRows,
				cand.ResultMeta.ResultBytes, cand.ResultMeta.Truncated,
				truncateText(cand.ResultMeta.TruncationReason, 32), rejectionReason, endedAt)
			if err != nil {
				return classifyPGError(err)
			}
			if affected, aerr := updateRes.RowsAffected(); aerr != nil || affected != 1 {
				return codeError(CodeCoordinatorUnavailable)
			}

			// Insert the unique allowlist outbox projection in the same tx.
			projection := buildUsageProjection(inv, finalStatus, finalCode, cand, startedAt, endedAt)
			projectionJSON, err := json.Marshal(projection)
			if err != nil {
				return codeError(CodeOutputEncodingError)
			}
			if err := insertOutboxProjection(txCtx, tx, inv, string(projectionJSON), endedAt); err != nil {
				return err
			}

			// Apply the lease disposition in the same tx, CAS on the handle.
			if lease != nil && lease.valid() {
				sqlStartedText := ""
				if leaseSQLStarted.Valid {
					sqlStartedText = leaseSQLStarted.Time.UTC().Format(time.RFC3339Nano)
				}
				if err := a.applyLeaseDisposition(txCtx, tx, *lease, leasePhase, leaseTerminal,
					evidenceID, evidenceJSON, sqlStartedText); err != nil {
					return err
				}
			}

			var terminalVersion int64
			if err := tx.QueryRowContext(txCtx, `
SELECT terminal_version FROM business_data_query_logs WHERE query_id = $1`,
				inv.QueryID()).Scan(&terminalVersion); err != nil {
				return classifyPGError(err)
			}
			result = FinalizedResult{
				Token: FinalizationToken{
					queryID: inv.QueryID(), eventKey: inv.EventKey(),
					terminalVersion: terminalVersion, committedAt: endedAt,
				},
				Status: finalStatus,
				Code:   finalCode,
			}
			if finalCode == "" {
				result.RPCBytes = rpcBytes
			}
			return nil
		})
	if err != nil {
		if errors.Is(err, errOutboxConflict) {
			a.markOutboxConflict(ctx, inv.EventKey())
			return FinalizedResult{}, codeError(CodeCoordinatorUnavailable)
		}
		return FinalizedResult{}, err
	}
	return result, nil
}

// markOutboxConflict persists the conflicting state on the existing outbox
// row using the bounded maintenance pool after the Finalize rollback. It never
// writes results or parameters and never re-executes SQL.
func (a *PGBeginAdmission) markOutboxConflict(ctx context.Context, eventKey string) {
	if a == nil || a.pools == nil || eventKey == "" {
		return
	}
	_ = a.pools.withMaintenanceTx(ctx, a.now().Add(PGTxBudgetCap), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			_, err := tx.ExecContext(txCtx, `
UPDATE business_data_usage_outbox
SET state = 'conflicting', last_code = 'conflicting_writer', updated_at = clock_timestamp()
WHERE event_key = $1`, eventKey)
			return err
		})
}

// finalizeDecision revalidates the identity and, when compiled, the source/
// grants in the Finalizer lock order, then returns the final fixed code/status
// and RPC bytes to persist. It performs no writes.
func (a *PGBeginAdmission) finalizeDecision(
	ctx context.Context,
	tx *sql.Tx,
	inv *VerifiedInvocation,
	_ *LeaseHandle,
	cand FinalizationCandidate,
) (Code, string, []byte, error) {
	denial := func(denied Code) (Code, string, []byte, error) {
		code := codeForStage(cand, denied)
		return code, fixedCodeToAuditStatus(code), failureRPC(inv, cand, code), nil
	}
	// 1. owner user FOR SHARE.
	owner, err := lockBusinessOwner(ctx, tx, inv.UserID(), false)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return denial(CodePermissionDenied)
		}
		return "", "", nil, classifyPGError(err)
	}
	if !owner.active || owner.deletedAt.Valid {
		return denial(CodePermissionDenied)
	}
	if !owner.systemAdmin {
		// A role denial is always neutral, even if an earlier candidate
		// carried a source/schema error. An encoded success whose owner
		// was demoted is discarded and recorded as revoked_before_return.
		code := CodePermissionDenied
		if cand.Code == "" && len(cand.CandidateRPC) > 0 {
			code = CodeRevokedBeforeReturn
		}
		return code, fixedCodeToAuditStatus(code), failureRPC(inv, cand, code), nil
	}

	// 2. key FOR SHARE: owner, revoked, expiry, hash.
	var ownerUser sql.NullString
	var keyHash string
	var revoked, expires sql.NullTime
	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `
SELECT owner_user_id, key_hash, revoked_at, expires_at, clock_timestamp()
FROM tenant_api_keys WHERE id = $1 FOR SHARE`, inv.KeyID()).
		Scan(&ownerUser, &keyHash, &revoked, &expires, &dbNow); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return denial(CodePermissionDenied)
		}
		return "", "", nil, classifyPGError(err)
	}
	if !ownerUser.Valid || ownerUser.String != inv.UserID() || revoked.Valid ||
		(expires.Valid && !dbNow.Before(expires.Time)) ||
		!keyHashMatches(keyHash, inv.expectedKeyHashCopy()) {
		return denial(CodePermissionDenied)
	}

	// 3. If compiled or metadata, revalidate source/table/grant/field grants in
	// the Finalizer lock order. Policy flags (enabled/allow_isolated_access)
	// are revalidated in the same transaction by the caller before commit.
	if cand.Snapshot.SourceID != "" {
		revalidate := revalidateCompiledAuthority
		if inv.ToolName() == ToolListDataTables || inv.ToolName() == ToolGetTableSchema {
			revalidate = revalidateMetadataAuthority
		}
		denied, err := revalidate(ctx, tx, inv, cand)
		if err != nil {
			return "", "", nil, err
		}
		if denied {
			// A previously-authorized query (candidate success or any
			// compiled attempt) whose authorization was revoked before
			// commit maps to REVOKED_BEFORE_RETURN. A pre-SQL fixed denial
			// keeps its own denial code.
			code := CodeRevokedBeforeReturn
			if !cand.Dispatched && cand.Code != "" && cand.Code.Valid() {
				code = cand.Code
			}
			return code, fixedCodeToAuditStatus(code), failureRPC(inv, cand, code), nil
		}
	}

	// The requested outcome is accepted only when revalidation passed.
	if cand.Code == "" {
		if len(cand.CandidateRPC) == 0 {
			return denial(CodeOutputEncodingError)
		}
		status := "succeeded"
		if cand.ResultMeta.Truncated {
			status = "truncated"
		}
		return "", status, cand.CandidateRPC, nil
	}
	finalCode := cand.Code
	if !finalCode.Valid() {
		finalCode = CodeInvalidArguments
	}
	return finalCode, fixedCodeToAuditStatus(finalCode), failureRPC(inv, cand, finalCode), nil
}

// codeForStage maps a pre-compile denial to a coherent fixed code for the
// attempt stage (pre-compile failures keep the original code where valid).
func codeForStage(cand FinalizationCandidate, denied Code) Code {
	if cand.Stage == StageAdmitted || cand.Stage == StageDispatched || cand.Stage == StageEncoded {
		return denied
	}
	if cand.Code.Valid() && cand.Code != "" {
		return cand.Code
	}
	return denied
}

// failureRPC returns the bounded allowlisted failure RPC. It prefers the
// pre-encoded map; otherwise encodes the fixed failure payload purely in
// memory (no DB/network).
func failureRPC(inv *VerifiedInvocation, cand FinalizationCandidate, code Code) []byte {
	if cand.FailureRPC != nil {
		if raw, ok := cand.FailureRPC[code]; ok && len(raw) > 0 {
			return raw
		}
	}
	enc := NewEncoder(MaxRPCBytes)
	raw, err := enc.EncodeFailure(cand.RequestID, inv.QueryID(), code)
	if err != nil {
		return nil
	}
	return raw
}

func revalidateCompiledAuthority(
	ctx context.Context,
	tx *sql.Tx,
	inv *VerifiedInvocation,
	cand FinalizationCandidate,
) (bool, error) {
	_ = inv
	src := cand.Snapshot
	if err := validateTrustedSourceTx(ctx, tx, src.SourceID, src.CatalogVersion,
		src.SourceVersion, cand.TableID, cand.References); err != nil {
		return true, nil
	}
	// source FOR SHARE.
	var enabled bool
	var catalogVersion, configVersion int64
	var tombstone sql.NullTime
	if err := tx.QueryRowContext(ctx, `
SELECT enabled, catalog_version, config_version, tombstone_at FROM business_data_sources
WHERE source_id = $1 FOR SHARE`, src.SourceID).Scan(&enabled, &catalogVersion, &configVersion, &tombstone); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, classifyPGError(err)
	}
	if !enabled || tombstone.Valid || catalogVersion != src.CatalogVersion || configVersion != src.SourceVersion {
		return true, nil
	}
	var queryEnabled bool
	var tableCatalog int64
	if err := tx.QueryRowContext(ctx, `
SELECT query_enabled, catalog_version FROM business_data_tables
WHERE source_id = $1 AND table_id = $2 FOR SHARE`, src.SourceID, cand.TableID).
		Scan(&queryEnabled, &tableCatalog); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, classifyPGError(err)
	}
	if !queryEnabled || tableCatalog != src.CatalogVersion {
		return true, nil
	}
	var grantID, actions string
	var rowPolicy sql.NullString
	var grantVersion int64
	var notBefore, grantExpires, grantRevoked sql.NullTime
	if err := tx.QueryRowContext(ctx, `
SELECT grant_id::text, actions::text, row_policy_id::text, version,
       not_before, expires_at, revoked_at
FROM business_data_grants
WHERE source_id = $1 AND user_id = $2 AND table_id = $3 FOR SHARE`,
		src.SourceID, inv.UserID(), cand.TableID).Scan(&grantID, &actions, &rowPolicy,
		&grantVersion, &notBefore, &grantExpires, &grantRevoked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, classifyPGError(err)
	}
	var dbNow time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&dbNow); err != nil {
		return false, classifyPGError(err)
	}
	if grantRevoked.Valid || rowPolicy.Valid || grantVersion != src.GrantVersion ||
		!jsonbBoolTrue(actions, "query") || !jsonbBoolTrue(actions, "discover") || !jsonbBoolTrue(actions, "schema") ||
		(notBefore.Valid && dbNow.Before(notBefore.Time)) ||
		(grantExpires.Valid && !dbNow.Before(grantExpires.Time)) {
		return true, nil
	}
	refs := append([]Reference(nil), cand.References...)
	sort.Slice(refs, func(i, j int) bool { return refs[i].CanonicalKey() < refs[j].CanonicalKey() })
	for _, ref := range refs {
		if err := validateReferenceGrant(ctx, tx, grantID, cand.TableID, ref); err != nil {
			if CodeOf(err) == CodePermissionDenied {
				return true, nil
			}
			return false, err
		}
	}
	return false, nil
}

// finalizeLeaseDisposition computes the terminal/quarantine disposition for
// the lease inside the Finalize tx (lease row locked after the audit row).
// Only an explicitly requested terminal outcome that is actually safe (never
// dispatched, a confirmed clean finish, or persisted bound termination
// evidence for this exact handle) terminalizes and releases PG quota; every
// other case quarantines and retains capacity.
func (a *PGBeginAdmission) finalizeLeaseDisposition(
	ctx context.Context,
	tx *sql.Tx,
	lease *LeaseHandle,
	cand FinalizationCandidate,
	finalStatus string,
) (LeaseDisposition, string, bool, string, string, error) {
	if lease == nil || !lease.valid() {
		return LeaseDispositionTerminal, "", false, "", "", nil
	}
	var phase string
	var revision int64
	var terminalAt sql.NullTime
	var confirmedAt sql.NullTime
	var evidenceID string
	var evidence sql.NullString
	var dispatchIntentAt sql.NullTime
	if err := tx.QueryRowContext(ctx, `
SELECT phase, revision, terminal_at, termination_confirmed_at, evidence_id,
       evidence::text, dispatch_intent_at
FROM business_data_query_leases WHERE query_id = $1 FOR UPDATE`, lease.queryID).
		Scan(&phase, &revision, &terminalAt, &confirmedAt, &evidenceID, &evidence, &dispatchIntentAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return LeaseDispositionQuarantined, "", false, "", "", codeError(CodeCoordinatorUnavailable)
		}
		return LeaseDispositionQuarantined, "", false, "", "", classifyPGError(err)
	}
	_ = phase
	_ = finalStatus
	if terminalAt.Valid {
		// Already terminal (idempotent re-entry); no further lease write.
		return LeaseDispositionTerminal, "terminal", true, evidenceID, evidence.String, nil
	}
	if revision != lease.revision {
		// Stale handle: never terminalize on a stale revision.
		return LeaseDispositionQuarantined, "quarantined", false, evidenceID, evidence.String, nil
	}
	confirmed := confirmedAt.Valid && evidenceID != "" && evidenceID == cand.EvidenceID
	cleanFinish := cand.CleanFinish && cand.Dispatched
	notDispatched := !cand.Dispatched && !dispatchIntentAt.Valid
	safeTerminal := false
	if cand.Disposition == LeaseDispositionTerminal {
		switch {
		case notDispatched:
			safeTerminal = true
		case cleanFinish:
			safeTerminal = true
		case confirmed:
			safeTerminal = true
		}
	}
	if safeTerminal {
		return LeaseDispositionTerminal, "terminal", true, evidenceID, evidence.String, nil
	}
	return LeaseDispositionQuarantined, "quarantined", false, evidenceID, evidence.String, nil
}

func (a *PGBeginAdmission) applyLeaseDisposition(
	ctx context.Context,
	tx *sql.Tx,
	lease LeaseHandle,
	phase string,
	terminal bool,
	evidenceID, evidenceJSON, sqlStartedText string,
) error {
	if phase == "" {
		return nil
	}
	if terminal {
		var newRevision int64
		err := tx.QueryRowContext(ctx, `
UPDATE business_data_query_leases SET
  phase = 'terminal',
  dispatch_state = CASE WHEN dispatch_intent_at IS NOT NULL THEN 'possibly_sent' ELSE dispatch_state END,
  sql_started_at = COALESCE(sql_started_at, NULLIF($8::text, '')::timestamptz),
  terminal_at = clock_timestamp(),
  evidence_id = CASE WHEN $6 <> '' THEN $6 ELSE evidence_id END,
  evidence = CASE WHEN $7::text <> '' THEN $7::jsonb ELSE evidence END,
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND terminal_at IS NULL
RETURNING revision`,
			lease.queryID, lease.instance, lease.boot, lease.token, lease.revision,
			evidenceID, evidenceJSON, sqlStartedText).Scan(&newRevision)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return classifyPGError(err)
			}
			// Idempotent re-entry: verify it is already terminal.
			var already sql.NullTime
			if qerr := tx.QueryRowContext(ctx, `
SELECT terminal_at FROM business_data_query_leases WHERE query_id = $1`,
				lease.queryID).Scan(&already); qerr != nil || !already.Valid {
				return codeError(CodeCoordinatorUnavailable)
			}
			return nil
		}
		return nil
	}
	if phase == "quarantined" {
		var newRevision int64
		err := tx.QueryRowContext(ctx, `
UPDATE business_data_query_leases SET
  phase = 'quarantined',
  quarantined_at = COALESCE(quarantined_at, clock_timestamp()),
  evidence_id = CASE WHEN $6 <> '' THEN $6 ELSE evidence_id END,
  evidence = CASE WHEN $7::text <> '' THEN $7::jsonb ELSE evidence END,
  revision = revision + 1,
  updated_at = clock_timestamp()
WHERE query_id = $1 AND holder_instance = $2 AND holder_boot = $3
  AND attempt_token = $4 AND revision = $5
  AND terminal_at IS NULL
RETURNING revision`,
			lease.queryID, lease.instance, lease.boot, lease.token, lease.revision,
			evidenceID, evidenceJSON).Scan(&newRevision)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return classifyPGError(err)
			}
		}
		return nil
	}
	return nil
}

// AllowlistedUsageProjection is the sole usage projection written atomically
// into business_data_usage_outbox. It carries only fixed attribution, counts,
// latency and fixed status/code, never results or parameter values.
type AllowlistedUsageProjection struct {
	EventKey       string `json:"event_key"`
	QueryID        string `json:"query_id"`
	PrincipalType  string `json:"principal_type"`
	PrincipalID    string `json:"user_id"`
	APIKeyID       int64  `json:"api_key_id"`
	CallerTenantID *int64 `json:"caller_tenant_id,omitempty"`
	EntryPoint     string `json:"entry_point"`
	ToolName       string `json:"tool_name"`
	ClientName     string `json:"client_name"`
	ClientVersion  string `json:"client_version"`
	ClientSource   string `json:"client_source"`
	TraceID        string `json:"trace_id"`
	Status         string `json:"status"`
	ErrorCode      string `json:"error_code,omitempty"`
	Success        bool   `json:"success"`
	ReturnedRows   int64  `json:"returned_rows"`
	ResultBytes    int64  `json:"result_bytes"`
	LatencyMs      int64  `json:"latency_ms"`
	OccurredAt     string `json:"occurred_at"`
}

func buildUsageProjection(
	inv *VerifiedInvocation,
	finalStatus string,
	finalCode Code,
	cand FinalizationCandidate,
	startedAt, endedAt time.Time,
) AllowlistedUsageProjection {
	success := finalStatus == "succeeded" || finalStatus == "truncated"
	code := ""
	if !success || finalCode != "" {
		code = string(finalCode)
	}
	latency := endedAt.Sub(startedAt).Milliseconds()
	if latency < 0 {
		latency = 0
	}
	return AllowlistedUsageProjection{
		EventKey:       inv.EventKey(),
		QueryID:        inv.QueryID(),
		PrincipalType:  "user",
		PrincipalID:    inv.UserID(),
		APIKeyID:       inv.KeyID(),
		CallerTenantID: inv.CallerTenantID(),
		EntryPoint:     string(inv.EntryPoint()),
		ToolName:       string(inv.ToolName()),
		ClientName:     inv.clientNameText(),
		ClientVersion:  inv.clientVersionText(),
		ClientSource:   inv.clientSourceText(),
		TraceID:        inv.TraceID(),
		Status:         finalStatus,
		ErrorCode:      code,
		Success:        success,
		ReturnedRows:   cand.ResultMeta.ReturnedRows,
		ResultBytes:    cand.ResultMeta.ResultBytes,
		LatencyMs:      latency,
		OccurredAt:     endedAt.UTC().Format(time.RFC3339Nano),
	}
}

func insertOutboxProjection(
	ctx context.Context,
	tx *sql.Tx,
	inv *VerifiedInvocation,
	projectionJSON string,
	now time.Time,
) error {
	// Attempt insert first (unique by event_key and query_id).
	res, err := tx.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox
  (event_key, query_id, namespace, projection, state, attempts, next_attempt_at, created_at, updated_at)
VALUES ($1, $2, $3, $4::jsonb, 'pending', 0, $5, $5, $5)
ON CONFLICT (event_key) DO NOTHING`,
		inv.EventKey(), inv.QueryID(), PGNamespaceDefault, projectionJSON, now)
	if err != nil {
		return classifyPGError(err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return classifyPGError(err)
	}
	if affected == 1 {
		return nil
	}
	// Existing event_key: compare stored projection against ours.
	var existingQueryID, existingProjection string
	var existingState string
	if err := tx.QueryRowContext(ctx, `
SELECT query_id::text, projection::text, state FROM business_data_usage_outbox
WHERE event_key = $1 FOR UPDATE`, inv.EventKey()).
		Scan(&existingQueryID, &existingProjection, &existingState); err != nil {
		return classifyPGError(err)
	}
	if existingState == "conflicting" {
		return codeError(CodeCoordinatorUnavailable)
	}
	if existingQueryID == inv.QueryID() && projectionsEqual(existingProjection, projectionJSON) {
		// Same attempt/query and identical allowlist projection: idempotent.
		return nil
	}
	if projectionsEqual(existingProjection, projectionJSON) && existingQueryID == inv.QueryID() {
		return nil
	}
	// Different projection or competing writer: mark conflicting and alert;
	// Finalize rolls back so the audit stays non-terminal for reconciliation.
	return errOutboxConflict
}

func projectionsEqual(a, b string) bool {
	var pa, pb map[string]any
	if err := json.Unmarshal([]byte(a), &pa); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &pb); err != nil {
		return false
	}
	// occurred_at is derived from the terminal commit clock and may differ
	// by microseconds across an idempotent re-entry; all authoritative fields
	// must match exactly.
	delete(pa, "occurred_at")
	delete(pb, "occurred_at")
	na, errA := json.Marshal(pa)
	nb, errB := json.Marshal(pb)
	if errA != nil || errB != nil {
		return false
	}
	return string(na) == string(nb)
}

// queryFingerprint hashes only the compiled template (never parameters).
func queryFingerprint(template string) string {
	if template == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(template))
	return hex.EncodeToString(sum[:])
}
