package businessdata

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Synthetic PostgreSQL integration tests. They run only when
// BUSINESSDATA_TEST_PG_DSN points at a disposable synthetic PostgreSQL
// database (no real business schema, credentials or data). The dedicated
// Linux CI job starts an isolated postgres service and sets this variable.
const envPGDSN = "BUSINESSDATA_TEST_PG_DSN"

func pgTestDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(envPGDSN)
	if dsn == "" {
		t.Skip("synthetic PostgreSQL not configured (BUSINESSDATA_TEST_PG_DSN unset)")
	}
	return dsn
}

// pgTestSchema loads the synthetic test schema from testdata.
func pgTestSchema(t *testing.T) string {
	t.Helper()
	path := filepath.Join("testdata", "pg_business_data_test_schema.sql")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read test schema: %v", err)
	}
	// Apply the actual additive migration after the frozen 003075 fixture.
	// This keeps test schema and production column/constraint definitions aligned.
	costMigration := filepath.Join("..", "..", "migrations", "versioned",
		"003076_business_data_cost_metadata.up.sql")
	costRaw, err := os.ReadFile(costMigration)
	if err != nil {
		t.Fatalf("read cost metadata migration: %v", err)
	}
	return string(raw) + "\n" + string(costRaw)
}

// pgResetSchema recreates the synthetic schema in a clean state.
func pgResetSchema(t *testing.T, dsn string) {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Drop everything in public schema for a clean slate.
	if _, err := admin.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	if _, err := admin.ExecContext(ctx, pgTestSchema(t)); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
}

type pgFixture struct {
	dsn        string
	pools      *PGPools
	control    *PGBeginAdmission
	admin      *sql.DB
	userID     string
	keyID      int64
	keyHash    string
	sourceID   string
	sourceGen  int64
	catalogVer int64
	grantVer   int64
	policyVer  int64
	sourceUUID string
}

const syntheticKeyHashHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func newPGFixture(t *testing.T) *pgFixture {
	t.Helper()
	dsn := pgTestDSN(t)
	pgResetSchema(t, dsn)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	userID := "user-synthetic-1"
	keyID := int64(42)
	sourceID := "source-synthetic-1"
	sourceUUID := "uuid-synthetic-source-1"
	// Seed identity and authority rows.
	execAll := func(q string, args ...any) {
		t.Helper()
		if _, err := admin.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed exec: %v", err)
		}
	}
	execAll(`INSERT INTO users (id, username, email, is_active, is_system_admin)
VALUES ($1,'syn','syn@example.invalid',true,true)`, userID)
	execAll(`INSERT INTO tenant_api_keys (id, owner_user_id, scope_type, name, key_hash) VALUES ($1,
		$2,'user_mcp','syn',$3)`,
		keyID, userID, syntheticKeyHashHex)
	execAll(`INSERT INTO business_data_sources (source_id, logical_id, enabled, host, port,
		database_name, tls_mode, server_uuid, config_version, catalog_version,
		credential_key_id, credential_ciphertext)
VALUES ($1,$2,true,'127.0.0.1',3306,'synth','',$3,3,1,'synthetic-key-id',
		'\x0102030405060708090a0b0c0d0e0f'::bytea)`,
		sourceID, sourceID, sourceUUID)
	execAll(`INSERT INTO business_data_tables (source_id, table_id, physical_name, catalog_version,
		query_enabled, stable_sort_key)
VALUES ($1,'sample_table','sample_table',1,true,'["id"]'::jsonb)`, sourceID)
	execAll(`INSERT INTO business_data_fields (source_id, table_id, field_id, ordinal,
		physical_name, mysql_type, nullable, encoding)
VALUES ($1,'sample_table','id',1,'id','bigint',false,'string')`, sourceID)
	execAll(`INSERT INTO business_data_policy (namespace, enabled, global_qps,
		max_concurrent_queries, per_user_max_concurrent_queries, audit_required, version)
VALUES ('business_data', true, 3, 3, 1, true, 1)`)
	execAll(`INSERT INTO business_data_quota_state (namespace, policy_version) VALUES ('business_data', 1)`)
	execAll(`INSERT INTO business_data_grants (grant_id, source_id, user_id, table_id, actions, version)
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb',$1,$2,'sample_table','{"discover":true,"schema":true,
		"query":true,"count_rows":true}'::jsonb,7)`, sourceID, userID)
	execAll(`INSERT INTO business_data_field_grants (grant_id, source_id, table_id, field_id,
		discover, schema, project, filter, "order", "group", "join", aggregate_ops)
VALUES ('bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb',$1,'sample_table','id',true,true,true,true,true,true,
		true,'["count","min","max"]'::jsonb)`, sourceID)

	pools, err := OpenPGPools(context.Background(), dsn, nil)
	if err != nil {
		t.Fatalf("open PG pools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	control, err := NewPGBeginAdmission(pools, "instance-test-1", nil, nil)
	if err != nil {
		t.Fatalf("new control: %v", err)
	}
	return &pgFixture{
		dsn: dsn, pools: pools, control: control, admin: admin,
		userID: userID, keyID: keyID, keyHash: syntheticKeyHashHex,
		sourceID: sourceID, sourceGen: 3, catalogVer: 1, grantVer: 7, policyVer: 1,
		sourceUUID: sourceUUID,
	}
}

func (f *pgFixture) sealInvocation(t *testing.T, queryID, eventKey string) *VerifiedInvocation {
	t.Helper()
	decoded, err := hex.DecodeString(f.keyHash)
	if err != nil {
		t.Fatal(err)
	}
	var hash [32]byte
	copy(hash[:], decoded)
	inv, err := SealVerifiedInvocation(PrincipalBinding{
		UserID:           f.userID,
		KeyID:            f.keyID,
		ExpectedKeyHash:  hash,
		EntryPoint:       EntryPointExternal,
		ToolName:         ToolQueryBusinessData,
		QueryID:          queryID,
		EventKey:         eventKey,
		TraceID:          "trace-" + queryID,
		AbsoluteDeadline: time.Now().Add(4 * time.Second),
		ClientName:       "synthetic-client",
		ClientVersion:    "1.0",
		ClientSource:     "test",
	})
	if err != nil {
		t.Fatalf("seal invocation: %v", err)
	}
	return inv
}

func (f *pgFixture) admissionInput() AdmissionInput {
	return AdmissionInput{
		SourceID: f.sourceID, TableID: "sample_table",
		CatalogVersion: f.catalogVer, SourceVersion: f.sourceGen,
		GrantVersion: f.grantVer, PolicyVersion: f.policyVer,
		References: []Reference{
			{Use: UseQuery, TableID: "sample_table", Position: "table"},
			{Use: UseProject, TableID: "sample_table", FieldID: "id", Position: "select"},
		},
	}
}

// PG1: single-process admission counts lease and rejects over per-user limit.
func TestPG1AdmissionAndConcurrencyLimit(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "11111111-1111-1111-1111-111111111111", "evt-pg1-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatalf("begin attempt: %v", err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatalf("admit first: %v", err)
	}
	if !lease.valid() || lease.revision != 1 {
		t.Fatalf("unexpected lease: %+v", lease)
	}
	// Second attempt for the same user must hit per-user limit.
	inv2 := f.sealInvocation(t, "22222222-2222-2222-2222-222222222222", "evt-pg1-b")
	attempt2, err := f.control.BeginAttempt(ctx, inv2)
	if err != nil {
		t.Fatalf("begin attempt 2: %v", err)
	}
	if _, err := f.control.AdmitExecution(ctx, attempt2, f.admissionInput()); CodeOf(err) != CodeConcurrencyLimited {
		t.Fatalf("second user admission expected CONCURRENCY_LIMITED, got %v", err)
	}
	// Auditor rows: one executing lease, starts retained.
	var leases int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("expected 1 active lease, got %d", leases)
	}
	var starts int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_starts`).Scan(&starts); err != nil {
		t.Fatal(err)
	}
	if starts != 1 {
		t.Fatalf("expected 1 query start, got %d", starts)
	}
	// Finalize the admitted attempt as not-dispatched denial and ensure the
	// lease is terminalized and quota released.
	attemptHandle := attempt
	res, err := f.control.Finalize(ctx, attemptHandle, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 1}, FailureRPC: map[Code][]byte{},
	})
	if err != nil {
		t.Fatalf("finalize cancel: %v", err)
	}
	if res.Status != "canceled" {
		t.Fatalf("expected canceled status, got %s", res.Status)
	}
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NOT NULL`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 1 {
		t.Fatalf("expected 1 terminal lease, got %d", leases)
	}
	// After terminalization, a new admission for the same user succeeds.
	attempt3, err := f.control.BeginAttempt(ctx, f.sealInvocation(t,
		"33333333-3333-3333-3333-333333333333", "evt-pg1-c"))
	if err != nil {
		t.Fatalf("begin attempt 3: %v", err)
	}
	if _, err := f.control.AdmitExecution(ctx, attempt3, f.admissionInput()); err != nil {
		t.Fatalf("admit after terminalize: %v", err)
	}
}

// PG2: revocation committed before Finalize revalidation denies delivery; a
// Finalize committed first cannot be recalled by a later revocation.
func TestPG2RevocationAndFinalizeOrdering(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "44444444-4444-4444-4444-444444444444", "evt-pg2-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	// Revoke the grant BEFORE Finalize.
	if _, err := f.admin.ExecContext(ctx, `UPDATE business_data_grants SET revoked_at = clock_timestamp()
WHERE source_id=$1 AND user_id=$2 AND table_id='sample_table'`, f.sourceID, f.userID); err != nil {
		t.Fatal(err)
	}
	// Candidate success RPC that should be denied on revalidation.
	enc := NewEncoder(MaxRPCBytes)
	candidate := mustEncodeSuccessCandidate(t, enc, inv.QueryID())
	res, err := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: "", Stage: StageEncoded, Dispatched: false, CleanFinish: true,
		Snapshot: AuthoritySnapshot{
			UserID: f.userID, SourceID: f.sourceID, CatalogVersion: f.catalogVersion(),
			SourceVersion: f.sourceGen, GrantVersion: f.grantVer,
		},
		TableID: "sample_table", CandidateRPC: candidate,
		References:  f.admissionInput().References,
		Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 2},
	})
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if res.Status != "revoked_before_return" {
		t.Fatalf("revoked-before-return expected, got status=%q code=%q", res.Status, res.Code)
	}
	if len(res.RPCBytes) != 0 {
		t.Fatalf("candidate success bytes must not be delivered after revocation; got %d bytes", len(res.RPCBytes))
	}
	var auditStatus string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus != "revoked_before_return" {
		t.Fatalf("audit status=%q, want revoked_before_return", auditStatus)
	}
	var outbox int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("terminal revoked attempt must write exactly one outbox row, got %d", outbox)
	}
}

// PG2b: Finalize commits first; a later revocation cannot recall the
// already-authorized response bytes.
func TestPG2bFinalizeBeforeRevokeCannotRecall(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "44444444-4444-4444-4444-444444444445", "evt-pg2-b")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	// Mark dispatch intent to model a dispatched clean finish.
	lease, err = f.control.MarkDispatchIntent(ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	enc := NewEncoder(MaxRPCBytes)
	candidate := mustEncodeSuccessCandidate(t, enc, inv.QueryID())
	res, err := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: "", Stage: StageEncoded, Dispatched: true, CleanFinish: true,
		Snapshot: AuthoritySnapshot{
			UserID: f.userID, SourceID: f.sourceID, CatalogVersion: f.catalogVer,
			SourceVersion: f.sourceGen, GrantVersion: f.grantVer,
		},
		TableID: "sample_table", CandidateRPC: candidate,
		References:  f.admissionInput().References,
		Disposition: LeaseDispositionTerminal, RequestID: RequestID{Int: 2},
	})
	if err != nil {
		t.Fatalf("finalize success: %v", err)
	}
	if res.Status != "succeeded" || len(res.RPCBytes) == 0 {
		t.Fatalf("expected committed success bytes, got status=%q bytes=%d", res.Status, len(res.RPCBytes))
	}
	// Revoke afterwards: the committed response is logically authorized.
	if _, err := f.admin.ExecContext(ctx, `UPDATE business_data_grants SET revoked_at = clock_timestamp()
WHERE source_id=$1 AND user_id=$2 AND table_id='sample_table'`, f.sourceID, f.userID); err != nil {
		t.Fatal(err)
	}
	var auditStatus string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus != "succeeded" {
		t.Fatalf("later revocation must not alter committed audit, got %q", auditStatus)
	}
	var outbox int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("committed success outbox count=%d want 1", outbox)
	}
}

func (f *pgFixture) catalogVersion() int64 { return f.catalogVer }

// PG3: fault after writes before commit rolls back all three terminal effects;
// lost commit acknowledgement discards bytes and never replays.
func TestPG3FinalizeAtomicityAndCommitUncertainty(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "55555555-5555-5555-5555-555555555555", "evt-pg3-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	// Roll back after writes.
	f.pools.testAfterWritesBeforeCommit = func() error { return errors.New("injected failure") }
	_, err = f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 3}, FailureRPC: map[Code][]byte{},
	})
	if err == nil {
		t.Fatalf("expected failure after writes")
	}
	f.pools.testAfterWritesBeforeCommit = nil
	// Nothing may have committed.
	var auditStatus string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus != "executing" {
		t.Fatalf("failed finalize must not change audit (want executing), got %q", auditStatus)
	}
	var outbox int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 0 {
		t.Fatalf("failed finalize must not write outbox, got %d", outbox)
	}
	// Now commit succeeds but acknowledgement is lost: bytes dropped.
	f.pools.testAfterCommitBeforeAck = func() error { return errors.New("lost ack") }
	_, err = f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 3}, FailureRPC: map[Code][]byte{},
	})
	f.pools.testAfterCommitBeforeAck = nil
	var uncertain *CommitUncertainError
	if !errors.As(err, &uncertain) {
		t.Fatalf("lost commit ack must produce CommitUncertainError, got %v", err)
	}
	// The commit actually persisted exactly one terminal audit/outbox.
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus != "canceled" {
		t.Fatalf("committed audit must be canceled, got %q", auditStatus)
	}
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("committed outbox must be exactly 1, got %d", outbox)
	}
}

// PG4: Confirm evidence validation, quarantine blocking and no TTL-based
// quota reclamation; wrong evidence rejected without state change.
func TestPG4LeaseEvidenceAndQuarantine(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "66666666-6666-6666-6666-666666666666", "evt-pg4-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	// CheckDispatch is read-only: revision unchanged, before intent.
	var revBefore int64
	_ = f.admin.QueryRowContext(ctx,
		`SELECT revision FROM business_data_query_leases WHERE query_id=$1`, inv.QueryID()).Scan(&revBefore)
	if err := f.control.CheckDispatch(ctx, lease); err != nil {
		t.Fatalf("check dispatch: %v", err)
	}
	var revAfter int64
	_ = f.admin.QueryRowContext(ctx,
		`SELECT revision FROM business_data_query_leases WHERE query_id=$1`, inv.QueryID()).Scan(&revAfter)
	if revAfter != revBefore {
		t.Fatalf("CheckDispatch changed revision %d -> %d", revBefore, revAfter)
	}
	// Mark dispatch intent: sql_started_at stays NULL.
	lease2, err := f.control.MarkDispatchIntent(ctx, lease)
	if err != nil {
		t.Fatalf("mark intent: %v", err)
	}
	if lease2.revision <= lease.revision {
		t.Fatalf("revision did not advance")
	}
	var sqlStarted sql.NullTime
	if err := f.admin.QueryRowContext(ctx,
		`SELECT sql_started_at FROM business_data_query_leases WHERE query_id=$1`,
		inv.QueryID()).Scan(&sqlStarted); err != nil {
		t.Fatal(err)
	}
	if sqlStarted.Valid {
		t.Fatalf("MarkDispatchIntent must not set sql_started_at")
	}
	// After dispatch intent, CheckDispatch must refuse re-dispatch.
	if err := f.control.CheckDispatch(ctx, lease2); err == nil {
		t.Fatalf("possibly_sent lease must be rejected by CheckDispatch")
	}
	// Stale handle must fail CheckDispatch.
	if err := f.control.CheckDispatch(ctx, lease); err == nil {
		t.Fatalf("stale handle must be rejected by CheckDispatch")
	}
	// Mark terminating; wrong evidence must be rejected.
	lease3, err := f.control.MarkTerminating(ctx, lease2, CodeCanceled)
	if err != nil {
		t.Fatalf("mark terminating: %v", err)
	}
	badEv := PGTerminationEvidence{
		QueryID: inv.QueryID(), InstanceID: lease3.instance, BootID: lease3.boot,
		AttemptToken: lease3.token, LeaseRevision: lease3.revision,
		SourceID: f.sourceID, SourceGeneration: f.sourceGen, ServerUUID: "wrong-server",
		ThreadID: 99, HolderFenced: true, ObservedInactive: true,
		Method: ObserverProcesslist, ObservedAt: time.Now(),
	}
	if _, err := f.control.ConfirmTerminated(ctx, lease3, badEv); err == nil {
		t.Fatalf("wrong server uuid evidence must be rejected")
	}
	// Confirm valid bound evidence on an already-quarantined lease is allowed
	// to persist evidence but must NOT change phase to terminal or free count.
	if _, err := f.control.Quarantine(ctx, lease3, CodeCanceled); err != nil {
		t.Fatalf("quarantine: %v", err)
	}
	// Use a fresh separate lease to validate ConfirmTerminated happy path
	// before quarantine, because CAS revision advanced. Finish this lease by
	// successful evidence through a new attempt fixture is not needed here;
	// verify quarantined still active below.
	var active int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("quarantined lease must remain active/counted, got %d", active)
	}
	// Expire the lease's expires_at: TTL must not reduce active count.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_query_leases SET expires_at = clock_timestamp() - interval '1 hour' WHERE 
		query_id=$1`, inv.QueryID()); err != nil {
		t.Fatal(err)
	}
	// New admission for the same user must still be refused (per-user=1).
	invOther := f.sealInvocation(t, "77777777-7777-7777-7777-777777777777", "evt-pg4-b")
	attemptOther, err := f.control.BeginAttempt(ctx, invOther)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.control.AdmitExecution(ctx, attemptOther, f.admissionInput())
	if CodeOf(err) != CodeConcurrencyLimited {
		t.Fatalf("expired/quarantined lease must still count, got %v", err)
	}
	// CheckDispatch on expired lease must refuse.
	if err := f.control.CheckDispatch(ctx, lease3); err == nil {
		t.Fatalf("expired lease must fail CheckDispatch")
	}
}

// PG5: outbox conflict marks conflicting and rolls back the Finalize; same
// projection is idempotent. Cleanup/read draft checks rows.
func TestPG5OutboxConflictAndCleanupBoundary(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "88888888-8888-8888-8888-888888888888", "evt-pg5-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	// Pre-insert a conflicting outbox projection for the same event key.
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox (event_key, query_id, namespace, projection, state)
VALUES ($1, $2, 'business_data', '{"different":true}'::jsonb, 'pending')`,
		inv.EventKey(), inv.QueryID()); err != nil {
		t.Fatal(err)
	}
	_, err = f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 5}, FailureRPC: map[Code][]byte{},
	})
	if err == nil {
		t.Fatalf("conflicting outbox projection must fail Finalize")
	}
	var state string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT state FROM business_data_usage_outbox WHERE event_key=$1`, inv.EventKey()).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "conflicting" {
		t.Fatalf("conflicting outbox state expected, got %q", state)
	}
	// Audit must remain non-terminal because Finalize rolled back.
	var auditStatus string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus == "canceled" {
		t.Fatalf("audit must roll back on outbox conflict, got %q", auditStatus)
	}
}

// mustEncodeSuccessCandidate builds a synthetic success RPC candidate.
func mustEncodeSuccessCandidate(t *testing.T, enc *Encoder, queryID string) []byte {
	t.Helper()
	q, err := DecodeQuery(mustJSON(t, sampleQuery(nil)), syntheticCatalog(), DefaultQueryLimits())
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := Compile(q, syntheticCatalog(), syntheticGrant(), DefaultQueryLimits())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := enc.EncodeQueryResult(RequestID{Int: 2}, queryID, syntheticCatalog().Version, compiled.Columns(),
		QueryResult{Columns: compiled.Columns(), Rows: []Row{{int64(1)}}, ObservedRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

var _ = fmt.Sprintf

// PG7: ConfirmTerminated happy path persists evidence only (no audit/outbox
// change, phase stays active/counted) and Finalize then terminalizes.
func TestPG7ConfirmEvidenceKeepsQuotaUntilFinalize(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "99999999-9999-9999-9999-999999999999", "evt-pg7-a")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	// Bind thread identity on the lease.
	lease, err = f.control.BindThreadIdentity(ctx, lease, f.sourceID, f.sourceGen, f.sourceUUID, 77)
	if err != nil {
		t.Fatalf("bind thread identity: %v", err)
	}
	lease, err = f.control.MarkDispatchIntent(ctx, lease)
	if err != nil {
		t.Fatalf("mark intent: %v", err)
	}
	lease, err = f.control.MarkTerminating(ctx, lease, CodeCanceled)
	if err != nil {
		t.Fatalf("mark terminating: %v", err)
	}
	ev := PGTerminationEvidence{
		QueryID: inv.QueryID(), InstanceID: lease.instance, BootID: lease.boot,
		AttemptToken: lease.token, LeaseRevision: lease.revision,
		SourceID: f.sourceID, SourceGeneration: f.sourceGen, ServerUUID: f.sourceUUID,
		ThreadID: 77, HolderFenced: true, ObservedInactive: true,
		Method: ObserverProcesslist, ObservedAt: time.Now(),
	}
	lease, err = f.control.ConfirmTerminated(ctx, lease, ev)
	if err != nil {
		t.Fatalf("confirm termination: %v", err)
	}
	// Evidence persisted but phase not terminal and capacity still counted.
	var phase string
	var terminalAt sql.NullTime
	if err := f.admin.QueryRowContext(ctx, `SELECT phase,
		terminal_at FROM business_data_query_leases WHERE query_id=$1`, inv.QueryID()).Scan(&phase,
		&terminalAt); err != nil {
		t.Fatal(err)
	}
	if phase == "terminal" || terminalAt.Valid {
		t.Fatalf("ConfirmTerminated must not terminalize lease: phase=%q terminal=%v", phase, terminalAt.Valid)
	}
	var auditStatus string
	if err := f.admin.QueryRowContext(ctx,
		`SELECT status FROM business_data_query_logs WHERE query_id=$1`, inv.QueryID()).Scan(&auditStatus); err != nil {
		t.Fatal(err)
	}
	if auditStatus == "canceled" {
		t.Fatalf("ConfirmTerminated must not write terminal audit, got %q", auditStatus)
	}
	var outbox int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 0 {
		t.Fatalf("ConfirmTerminated must not write outbox, got %d", outbox)
	}
	// Finalize with the confirmed evidence terminalizes and writes audit/outbox.
	res, err := f.control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageDispatched, Dispatched: true,
		Snapshot: AuthoritySnapshot{
			UserID: f.userID, SourceID: f.sourceID, CatalogVersion: f.catalogVer,
			SourceVersion: f.sourceGen, GrantVersion: f.grantVer,
		},
		TableID: "sample_table", References: f.admissionInput().References,
		Disposition: LeaseDispositionTerminal, EvidenceID: ev.EvidenceID(),
		RequestID: RequestID{Int: 7}, FailureRPC: map[Code][]byte{},
	})
	if err != nil {
		t.Fatalf("finalize with evidence: %v", err)
	}
	if res.Status != "canceled" {
		t.Fatalf("expected canceled, got %q", res.Status)
	}
	if err := f.admin.QueryRowContext(ctx,
		`SELECT phase FROM business_data_query_leases WHERE query_id=$1`, inv.QueryID()).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "terminal" {
		t.Fatalf("Finalize with confirmed evidence must terminalize, got %q", phase)
	}
}

// PG6: identical outbox projection for the same attempt is idempotent success
// (no duplicate row, no error); a true conflict marks conflicting. Also the
// authenticated denial (not-dispatched) and rate_limited terminal states are
// persisted with exactly one outbox row.
func TestPG6IdempotentOutboxAndAuthenticatedDenial(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	// Authenticated denial before admission: no lease, still one terminal
	// audit + one allowlist outbox projection.
	inv := f.sealInvocation(t, "88888888-8888-8888-8888-888888888889", "evt-pg6-denied")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.control.Finalize(ctx, attempt, nil, FinalizationCandidate{
		Code: CodeInvalidArguments, Stage: StageCompile, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 6}, FailureRPC: map[Code][]byte{},
	})
	if err != nil {
		t.Fatalf("finalize denial: %v", err)
	}
	if res.Status != "invalid" {
		t.Fatalf("expected invalid status, got %q", res.Status)
	}
	var outbox int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("authenticated denial must write exactly one outbox, got %d", outbox)
	}
	// Identical projection pre-inserted for same query -> Finalize idempotent.
	inv2 := f.sealInvocation(t, "88888888-8888-8888-8888-888888888890", "evt-pg6-idem")
	attempt2, err := f.control.BeginAttempt(ctx, inv2)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-insert matching projection built the same way as Finalize will.
	// Fix the clocks so latency_ms is deterministic (started_at 100ms before
	// the fixed terminal clock).
	fixed := time.Now().UTC().Truncate(time.Second)
	f.pools.now = func() time.Time { return fixed }
	f.control.now = func() time.Time { return fixed }
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_query_logs SET started_at = $2 WHERE query_id = $1`,
		inv2.QueryID(), fixed.Add(-100*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	proj := buildUsageProjection(inv2, "invalid", CodeInvalidArguments, FinalizationCandidate{
		RequestID: RequestID{Int: 6}, ResultMeta: ResultMeta{},
	}, fixed.Add(-100*time.Millisecond), fixed)
	raw, _ := json.Marshal(proj)
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_usage_outbox
(event_key, query_id, namespace, projection, state) VALUES ($1,$2,'business_data',$3::jsonb,'pending')`,
		inv2.EventKey(), inv2.QueryID(), string(raw)); err != nil {
		t.Fatal(err)
	}
	res2, err := f.control.Finalize(ctx, attempt2, nil, FinalizationCandidate{
		Code: CodeInvalidArguments, Stage: StageCompile, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 6}, FailureRPC: map[Code][]byte{},
	})
	if err != nil {
		t.Fatalf("idempotent finalize: %v", err)
	}
	if res2.Status != "invalid" {
		t.Fatalf("expected invalid, got %q", res2.Status)
	}
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`, inv2.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 1 {
		t.Fatalf("idempotent outbox must stay 1 row, got %d", outbox)
	}
}
