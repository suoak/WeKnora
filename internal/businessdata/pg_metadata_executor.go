package businessdata

import (
	"context"
	"time"
)

// MetadataRequest is the trusted input for one metadata tool call
// (list_data_tables or get_data_table_schema). The source is a server-side
// logical ID; no client connection details, SQL or catalog objects are
// accepted. TableID is required only for get_data_table_schema.
type MetadataRequest struct {
	Attempt   AttemptHandle
	Inv       *VerifiedInvocation
	RequestID RequestID
	SourceID  string
	TableID   string
}

// MetadataResult mirrors the PG query result for metadata tools: frozen
// single-TextContent RPC bytes are released only after Finalize commits.
type MetadataResult struct {
	QueryID  string
	Status   string
	RPCBytes []byte
}

// MetadataExecutor runs list_data_tables and get_data_table_schema under the
// same global PG admission namespace, short operation lease and single
// Finalize transaction as query_business_data, without opening any MySQL
// session or sending business SQL. It never sets sql_started_at/template.
type MetadataExecutor struct {
	Control *PGBeginAdmission
	Encoder *Encoder
	Now     NowFunc
}

func (x *MetadataExecutor) now() time.Time {
	if x != nil && x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

func (x *MetadataExecutor) encoder() *Encoder {
	if x != nil && x.Encoder != nil {
		return x.Encoder
	}
	return NewEncoder(MaxRPCBytes)
}

// Execute runs one authenticated metadata tool call. BeginAttempt is the
// first durable step, mirroring PGExecutor.Execute, so every authenticated
// metadata call is audited as started and finalized exactly once. All
// refusals finalize as a fixed terminal status; bytes are returned only after
// the single Finalize commit. Admission failures (rate/concurrency/policy/
// grants/source) cause zero metadata reads and zero SQL.
func (x *MetadataExecutor) Execute(ctx context.Context, req MetadataRequest) (*MetadataResult, error) {
	if x == nil || x.Control == nil {
		return nil, codeError(CodeCoordinatorUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Inv == nil || !validQueryID(req.Inv.QueryID()) {
		return nil, codeError(CodeInvalidArguments)
	}
	inv := req.Inv
	if req.Attempt.inv != nil && (req.Attempt.inv.QueryID() != inv.QueryID() ||
		req.Attempt.inv.UserID() != inv.UserID() || req.Attempt.inv.KeyID() != inv.KeyID()) {
		return nil, codeError(CodeInvalidArguments)
	}
	earlyFailure := func(code Code) (*MetadataResult, error) {
		if req.Attempt.inv == nil {
			return nil, codeError(code)
		}
		return x.finalizeMetadataFailure(ctx, req.Attempt, nil,
			&FinalizationCandidate{RequestID: req.RequestID}, code)
	}
	tool := inv.ToolName()
	if tool != ToolListDataTables && tool != ToolGetTableSchema {
		return nil, codeError(CodeInvalidArguments)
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

	started := req.Attempt
	if started.inv == nil {
		var berr error
		started, berr = x.Control.BeginAttempt(attemptCtx, inv)
		if berr != nil {
			return nil, fixedPublicError(berr, CodeAuditUnavailable)
		}
	}
	cand := FinalizationCandidate{RequestID: req.RequestID}
	failFinalize := func(code Code) (*MetadataResult, error) {
		if code == CodeInvalidArguments || !code.Valid() {
			code = CodeInvalidArguments
		}
		cand.Code = code
		// StageEncoded mirrors the assembly denial path: if Finalize live
		// revalidation fails, PERMISSION_DENIED is reported rather than masked
		// by the originally requested denial code. No lease was dispatched.
		cand.Stage = StageEncoded
		cand.Disposition = LeaseDispositionTerminal
		res, ferr := x.Control.Finalize(ctx, started, nil, cand)
		if ferr != nil {
			return nil, fixedPublicError(ferr, code)
		}
		if res.Code != "" {
			return nil, &Error{Code: res.Code, QueryID: inv.QueryID()}
		}
		return nil, &Error{Code: code, QueryID: inv.QueryID()}
	}
	if _, perr := ParseRequestID([]byte(idJSON(req.RequestID))); perr != nil {
		return failFinalize(CodeInvalidArguments)
	}
	if req.SourceID == "" || len(req.SourceID) > 128 || containsControl(req.SourceID) {
		return failFinalize(CodeInvalidArguments)
	}
	if tool == ToolGetTableSchema {
		if req.TableID == "" || !IsValidIdentifier(req.TableID) {
			return failFinalize(CodeInvalidArguments)
		}
	} else if req.TableID != "" {
		return failFinalize(CodeInvalidArguments)
	}
	if x.Control.pools == nil || x.Control.pools.business == nil {
		return failFinalize(CodeCoordinatorUnavailable)
	}

	// One atomic admission transaction: identity/key/source/catalog/grants/
	// policy/quota revalidation, rolling QPS and concurrency counts, short
	// operation lease insert and audit row transition to executing.
	admitCtx, cancelAdmit := context.WithDeadline(attemptCtx, x.now().Add(PGTxBudgetCap))
	lease, authority, aerr := x.Control.AdmitMetadata(admitCtx, started, MetadataAdmissionInput{
		SourceID: req.SourceID, TableID: req.TableID,
	})
	cancelAdmit()
	if aerr != nil {
		code := fixedMetadataCode(aerr)
		switch code {
		case CodeRateLimited, CodeConcurrencyLimited, CodeCoordinatorUnavailable,
			CodeBusinessDataDisabled, CodePermissionDenied, CodeInvalidArguments,
			CodeSchemaChanged, CodeSourceUnavailable:
			return failFinalize(code)
		default:
			return failFinalize(CodeCoordinatorUnavailable)
		}
	}
	if !lease.valid() {
		return failFinalize(CodeCoordinatorUnavailable)
	}
	cand.Stage = StageAdmitted
	cand.Snapshot = authority.Snapshot
	cand.TableID = req.TableID
	cand.MetadataHash = authority.VisibilityHash
	if err := budget.CheckContext(attemptCtx, x.now()); err != nil {
		return x.finalizeMetadataFailure(attemptCtx, started, &lease, &cand, CodeOf(err))
	}

	// Build the strict, ACL-filtered payload from the locked admission
	// snapshot. Hidden tables/fields/relations are omitted; no physical
	// identifiers, counts or connection configuration leave the catalog.
	var payload any
	if tool == ToolListDataTables {
		tables := VisibleTables(authority.Catalog, authority.Grant)
		items := make([]TableActionPayload, 0, len(tables))
		for _, t := range tables {
			items = append(items, TableActionPayload{
				TableID: t.TableID, DisplayName: t.DisplayName, Actions: t.Actions,
			})
		}
		payload = ListTablesPayload{
			QueryID: inv.QueryID(), Status: "succeeded",
			SchemaVersion: authority.Catalog.Version, Tables: items,
		}
	} else {
		fields := VisibleFields(authority.Catalog, authority.Grant, req.TableID)
		relations := VisibleRelations(authority.Catalog, authority.Grant, req.TableID)
		fieldItems := make([]FieldMeta, 0, len(fields))
		for _, f := range fields {
			fieldItems = append(fieldItems, FieldMeta{
				FieldID: f.FieldID, Type: f.Type, Nullable: f.Nullable,
				Encoding: f.Encoding, AllowedOps: f.AllowedOps,
			})
		}
		relationItems := make([]RelationMeta, 0, len(relations))
		for _, r := range relations {
			relationItems = append(relationItems, RelationMeta{
				RelationID: r.RelationID, TargetTableID: r.TargetTableID, Kind: "verified",
			})
		}
		payload = TableSchemaPayload{
			QueryID: inv.QueryID(), Status: "succeeded",
			SchemaVersion: authority.Catalog.Version, TableID: req.TableID,
			Fields: fieldItems, Relations: relationItems,
		}
	}
	encoded, eerr := x.encoder().EncodeMeta(req.RequestID, inv.QueryID(), payload)
	if eerr != nil {
		return x.finalizeMetadataFailure(attemptCtx, started, &lease, &cand, CodeOutputEncodingError)
	}
	if _, ok := rpcPayloadStatus(encoded); !ok {
		return x.finalizeMetadataFailure(attemptCtx, started, &lease, &cand, CodeOutputEncodingError)
	}

	cand.Stage = StageEncoded
	cand.Code = ""
	cand.CandidateRPC = encoded
	cand.Snapshot = authority.Snapshot
	cand.TableID = req.TableID
	cand.Disposition = LeaseDispositionTerminal
	cand.ResultMeta = ResultMeta{ResultBytes: int64(len(encoded))}
	res, ferr := x.Control.Finalize(ctx, started, &lease, cand)
	if ferr != nil {
		return nil, fixedPublicError(ferr, CodeCoordinatorUnavailable)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: inv.QueryID()}
	}
	if len(res.RPCBytes) == 0 {
		return nil, codeError(CodeOutputEncodingError)
	}
	return &MetadataResult{QueryID: inv.QueryID(), Status: "succeeded", RPCBytes: res.RPCBytes}, nil
}

// finalizeMetadataFailure terminalizes an admitted metadata attempt that
// failed after the lease was created but before any payload was released. The
// lease was never dispatched (no SQL), so Finalize terminalizes it safely;
// the locked snapshot is retained so the terminal transaction revalidates.
func (x *MetadataExecutor) finalizeMetadataFailure(
	ctx context.Context,
	attempt AttemptHandle,
	lease *LeaseHandle,
	cand *FinalizationCandidate,
	code Code,
) (*MetadataResult, error) {
	if !code.Valid() || code == CodeInvalidArguments {
		code = CodeCoordinatorUnavailable
	}
	// Keep the locked snapshot so Finalize revalidates and releases the
	// lease exactly once; no candidate RPC is supplied.
	cand.Code = code
	cand.Stage = StageEncoded
	cand.Disposition = LeaseDispositionTerminal
	cand.CandidateRPC = nil
	res, ferr := x.Control.Finalize(ctx, attempt, lease, *cand)
	if ferr != nil {
		return nil, fixedPublicError(ferr, code)
	}
	if res.Code != "" {
		return nil, &Error{Code: res.Code, QueryID: attempt.QueryID()}
	}
	return nil, &Error{Code: code, QueryID: attempt.QueryID()}
}

// fixedMetadataCode maps an admission/finalization error to a fixed code. It
// never returns driver text; unknown or malformed failures become
// COORDINATOR_UNAVAILABLE and SQL-style invalid arguments are rejected.
func fixedMetadataCode(err error) Code {
	if err == nil {
		return ""
	}
	if code := CodeOf(err); code.Valid() {
		return code
	}
	return CodeCoordinatorUnavailable
}
