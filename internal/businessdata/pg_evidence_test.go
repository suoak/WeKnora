package businessdata

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
)

// TestPGExecutorNoLocksHeldOutsideTx verifies the slow fake session does not
// hold PG row locks/connections while blocked: a second admin connection sees
// zero locks on the control tables between the admission commit and Finalize.
func TestPGExecutorNoLocksHeldOutsideTx(t *testing.T) {
	f, exec, sessProv, obs := newPGExecutorFixture(t)
	ctx := context.Background()
	queryEntered := make(chan struct{})
	releaseQuery := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseQuery) })
	defer release()
	sessProv.session.onQuery = func() {
		close(queryEntered)
		<-releaseQuery
	}
	obs.active = false
	req := pgExecRequest(t, f, "aaaaaaaa-2222-2222-2222-222222222221", "evt-no-locks")

	done := make(chan error, 1)
	go func() {
		_, err := exec.Execute(ctx, req)
		done <- err
	}()
	select {
	case <-queryEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("fake query never reached")
	}
	// Observe from a separate admin connection while Query is blocked.
	var locks int
	if err := f.admin.QueryRowContext(ctx, `
SELECT count(*) FROM pg_locks l
JOIN pg_class c ON c.oid = l.relation
WHERE l.pid <> pg_backend_pid()
  AND l.locktype = 'relation'
  AND c.relname IN ('business_data_query_leases', 'business_data_query_logs',
                    'business_data_usage_outbox', 'business_data_query_starts',
                    'business_data_quota_state', 'users', 'tenant_api_keys',
                    'business_data_sources', 'business_data_tables',
                    'business_data_grants', 'business_data_field_grants', 'business_data_policy')`,
	).Scan(&locks); err != nil {
		t.Fatalf("pg_locks query failed: %v", err)
	}
	if locks != 0 {
		t.Fatalf("PG control-table locks held outside tx during MySQL I/O: %d", locks)
	}
	if f.pools.business.Stats().InUse != 0 || f.pools.maintenance.Stats().InUse != 0 {
		t.Fatal("PG connection retained across external query I/O")
	}
	// Cleanup executes on the independent maintenance pool while the SQL
	// adapter remains blocked; its active audit/lease must remain untouched.
	cleaned, err := f.control.CleanupQueryLogs(ctx, "cleanup-during-sql", 90, 500)
	if err != nil || cleaned.Deleted != 0 {
		t.Fatalf("cleanup during external I/O: result=%+v err=%v", cleaned, err)
	}
	if status := pgAuditStatus(t, f, req.Inv.QueryID()); status != "executing" {
		t.Fatalf("cleanup altered active audit: %s", status)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
}

// TestPG6PoolSaturationAcquireBound verifies non-blocking local business-pool
// saturation refuses with COORDINATOR_UNAVAILABLE rather than queueing, and
// the maintenance pool remains independent.
func TestPG6PoolSaturationAcquireBound(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	// Occupy all business pool slots with open connections.
	conns := make([]*sql.Conn, 0, PGBusinessPoolMaxOpen)
	for i := 0; i < PGBusinessPoolMaxOpen; i++ {
		c, err := f.pools.business.Conn(ctx)
		if err != nil {
			t.Fatalf("grab business conn %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	start := time.Now()
	err := f.pools.withBusinessTx(ctx, time.Now().Add(time.Second), "00000000-0000-0000-0000-000000000000",
		func(context.Context, *sql.Tx, pgTxTiming) error { return nil })
	elapsed := time.Since(start)
	if CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("saturated business pool must refuse COORDINATOR_UNAVAILABLE, got %v", err)
	}
	if elapsed > PGConnAcquireTimeout+75*time.Millisecond {
		t.Fatalf("saturated business pool waited %v (unbounded queue?)", elapsed)
	}
	// Maintenance pool still works while business pool is saturated.
	if err := f.pools.withMaintenanceTx(ctx, time.Now().Add(time.Second), "",
		func(_ context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var one int
			return tx.QueryRow(`SELECT 1`).Scan(&one)
		}); err != nil {
		t.Fatalf("maintenance pool blocked by business saturation: %v", err)
	}
	for _, c := range conns {
		_ = c.Close()
	}
	// After release the business pool admits again.
	if err := f.pools.withBusinessTx(ctx, time.Now().Add(time.Second), "",
		func(ctx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var one int
			return tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
		}); err != nil {
		t.Fatalf("business pool failed after release: %v", err)
	}
}

// Exercise both independent protections: local in-flight refusal is immediate,
// whereas a saturated maintenance connection pool must respect acquire <=100ms.
func TestPG6LocalSlotsAndMaintenanceAcquireBound(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	for i := 0; i < PGBusinessPoolMaxOpen; i++ {
		f.pools.bizSlots <- struct{}{}
	}
	called := false
	start := time.Now()
	err := f.pools.withBusinessTx(ctx, time.Now().Add(time.Second), "",
		func(context.Context, *sql.Tx, pgTxTiming) error { called = true; return nil })
	for i := 0; i < PGBusinessPoolMaxOpen; i++ {
		<-f.pools.bizSlots
	}
	if CodeOf(err) != CodeCoordinatorUnavailable || called || time.Since(start) > PGConnAcquireTimeout {
		t.Fatalf("local slots did not refuse immediately: err=%v callback=%v elapsed=%v",
			err, called, time.Since(start))
	}
	conn, err := f.pools.maintenance.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	start = time.Now()
	err = f.pools.withMaintenanceTx(ctx, time.Now().Add(time.Second), "",
		func(context.Context, *sql.Tx, pgTxTiming) error { called = true; return nil })
	elapsed := time.Since(start)
	if CodeOf(err) != CodeCoordinatorUnavailable || called || elapsed > PGConnAcquireTimeout+75*time.Millisecond {
		t.Fatalf("maintenance acquire bound: err=%v callback=%v elapsed=%v", err, called, elapsed)
	}
	// Independent business connection remains usable during maintenance saturation.
	if err := f.pools.withBusinessTx(ctx, time.Now().Add(time.Second), "",
		func(ctx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			var one int
			return tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
		}); err != nil {
		t.Fatalf("maintenance saturation blocked business pool: %v", err)
	}
}

// TestPG6CleanupRetentionBoundary verifies terminal/old rows with no active
// lease and no pending/conflicting outbox may be deleted; started rows and
// rows referenced by an active lease or pending/conflicting outbox are kept;
// operation_id retry is idempotent and does not double-delete.
func TestPG6CleanupRetentionBoundary(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	seedLog := func(id, status string, ended time.Time, leaseTerminal bool, outboxState string) {
		t.Helper()
		var endedArg any
		if !ended.IsZero() {
			endedArg = ended
		}
		if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_query_logs
 (query_id, event_key, user_id, api_key_id, entry_point, tool_name,
  status, phase, started_at, ended_at)
VALUES ($1, $2, $3, $4, 'external', 'query_business_data', $5, $5, $6, $7)`,
			id, "evt-"+id, f.userID, f.keyID, status, ended.Add(-2*time.Second), endedArg); err != nil {
			t.Fatalf("seed log %s: %v", id, err)
		}
		if status == "started" || status == "executing" {
			return
		}
		if leaseTerminal {
			if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_query_leases
 (query_id, namespace, user_id, source_id, source_generation, holder_instance, holder_boot,
  attempt_token, revision, phase, dispatch_state, deadline, expires_at, terminal_at, created_at, updated_at)
VALUES ($1,'business_data',$2,$3,3,'i','b',$4,2,'terminal','not_sent',$5,$6,$5,clock_timestamp(),clock_timestamp())`,
				id, f.userID, f.sourceID, "tok-"+id, ended.Add(time.Second), ended.Add(2*time.Second)); err != nil {
				t.Fatalf("seed terminal lease %s: %v", id, err)
			}
		}
		if outboxState != "" {
			if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox (event_key, query_id, namespace, projection, state)
VALUES ($1,$2,'business_data','{"synthetic":true}'::jsonb,$3)`,
				"evt-"+id, id, outboxState); err != nil {
				t.Fatalf("seed outbox %s: %v", id, err)
			}
		}
	}
	old := time.Now().UTC().AddDate(0, 0, -120)
	fresh := time.Now().UTC().Add(-time.Hour)

	seedLog("cccccccc-0000-0000-0000-000000000001", "succeeded", old, true, "")        // deletable
	seedLog("cccccccc-0000-0000-0000-000000000002", "succeeded", old, true, "sent")    // deletable (sent outbox ok)
	seedLog("cccccccc-0000-0000-0000-000000000003", "started", time.Time{}, false, "") // never delete
	seedLog("cccccccc-0000-0000-0000-000000000004", "executing", old, false,
		"") // executing + ended? skipped by status
	seedLog("cccccccc-0000-0000-0000-000000000005", "succeeded", old, false, "pending")     // pending outbox kept
	seedLog("cccccccc-0000-0000-0000-000000000006", "succeeded", old, false, "conflicting") // conflicting outbox kept
	seedLog("cccccccc-0000-0000-0000-000000000007", "succeeded", fresh, true, "")           // not old kept
	seedLog("cccccccc-0000-0000-0000-000000000008", "canceled", old, false, "")             // active lease kept
	// Active (non-terminal) lease for 0008.
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_query_leases
 (query_id, namespace, user_id, source_id, source_generation, holder_instance, holder_boot,
  attempt_token, revision, phase, dispatch_state, deadline, expires_at, created_at, updated_at)
VALUES ($1,'business_data',$2,$3,3,'i','b',$4,1,'executing','not_sent',$5,$6,clock_timestamp(),clock_timestamp())`,
		"cccccccc-0000-0000-0000-000000000008", f.userID, f.sourceID, "tok-8",
		time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("seed active lease: %v", err)
	}

	// Need ended_at for the executing row 0004 to be non-null; set explicitly.
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_query_logs SET ended_at = $2 WHERE query_id=$1`,
		"cccccccc-0000-0000-0000-000000000004", old); err != nil {
		t.Fatal(err)
	}

	res, err := f.control.CleanupQueryLogs(ctx, "cleanup-op-1", 90, 500)
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if res.Deleted != 2 || res.AlreadyDone {
		t.Fatalf("first cleanup deleted=%d already=%v want 2/false", res.Deleted, res.AlreadyDone)
	}
	// The run record must carry the authoritative policy version, not a
	// literal sentinel: bump the policy version and verify it is recorded.
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_policy SET version=7 WHERE namespace='business_data'`); err != nil {
		t.Fatal(err)
	}
	cleanupAgain, err := f.control.CleanupQueryLogs(ctx, "cleanup-op-version", 90, 500)
	if err != nil {
		t.Fatalf("cleanup version run: %v", err)
	}
	if cleanupAgain.Deleted != 0 {
		t.Fatalf("version run deleted=%d want 0 (rows already removed)", cleanupAgain.Deleted)
	}
	var recordedVersion int64
	if err := f.admin.QueryRow(`SELECT policy_version FROM business_data_cleanup_runs WHERE operation_id=$1`,
		"cleanup-op-version").Scan(&recordedVersion); err != nil {
		t.Fatal(err)
	}
	if recordedVersion != 7 {
		t.Fatalf("cleanup run policy_version=%d want authoritative 7 (not literal 1)", recordedVersion)
	}
	for _, tc := range []struct {
		id     string
		exists bool
	}{
		{"cccccccc-0000-0000-0000-000000000001", false},
		{"cccccccc-0000-0000-0000-000000000002", false},
		{"cccccccc-0000-0000-0000-000000000003", true},
		{"cccccccc-0000-0000-0000-000000000004", true}, // executing status kept
		{"cccccccc-0000-0000-0000-000000000005", true},
		{"cccccccc-0000-0000-0000-000000000006", true},
		{"cccccccc-0000-0000-0000-000000000007", true},
		{"cccccccc-0000-0000-0000-000000000008", true},
	} {
		var n int
		if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs WHERE query_id=$1`,
			tc.id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (n == 1) != tc.exists {
			t.Errorf("query %s exists=%v want %v", tc.id, n == 1, tc.exists)
		}
	}
	// Idempotent retry of same operation is a no-op.
	res2, err := f.control.CleanupQueryLogs(ctx, "cleanup-op-1", 90, 500)
	if err != nil {
		t.Fatalf("cleanup retry: %v", err)
	}
	if !res2.AlreadyDone || res2.Deleted != 2 {
		t.Fatalf("retry should be idempotent AlreadyDone/2, got %+v", res2)
	}
	// A crashed run (running state) cannot be replayed under same op id
	// (refuse), preventing partial double-delete.
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_cleanup_runs (operation_id, fixed_cutoff, state) VALUES ('cleanup-op-crashed',
		clock_timestamp(), 'running')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.CleanupQueryLogs(ctx, "cleanup-op-crashed", 90, 500); err == nil {
		t.Fatalf("concurrent/running cleanup operation must be refused")
	}

	// Also verify failure after writes rolls back delete+cursor+counts.
	seedLog("cccccccc-0000-0000-0000-000000000009", "succeeded", old, true, "")
	f.pools.testAfterWritesBeforeCommit = func() error { return context.DeadlineExceeded }
	_, err = f.control.CleanupQueryLogs(ctx, "cleanup-op-2", 90, 500)
	f.pools.testAfterWritesBeforeCommit = nil
	if err == nil {
		t.Fatalf("injected cleanup failure expected")
	}
	var n int
	_ = f.admin.QueryRow(`SELECT count(*) FROM business_data_query_logs WHERE 
		query_id='cccccccc-0000-0000-0000-000000000009'`).Scan(&n)
	if n != 1 {
		t.Fatalf("failed cleanup must roll back deletion, row gone")
	}
	if _, err := f.control.CleanupQueryLogs(ctx, "cleanup-op-2", 90, 500); err != nil {
		t.Fatalf("cleanup retry after rollback: %v", err)
	}
}

// TestPG7ConfirmObservedAtWindow verifies ConfirmTerminated rejects future or
// very old observation timestamps (bounded window).
func TestPG7ConfirmObservedAtWindow(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "99999999-9999-9999-9999-999999999998", "evt-pg7-window")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.control.AdmitExecution(ctx, attempt, f.admissionInput())
	if err != nil {
		t.Fatal(err)
	}
	lease, err = f.control.BindThreadIdentity(ctx, lease, f.sourceID, f.sourceGen, f.sourceUUID, 78)
	if err != nil {
		t.Fatal(err)
	}
	lease, err = f.control.MarkDispatchIntent(ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	lease, err = f.control.MarkTerminating(ctx, lease, CodeCanceled)
	if err != nil {
		t.Fatal(err)
	}
	base := PGTerminationEvidence{
		QueryID: inv.QueryID(), InstanceID: lease.instance, BootID: lease.boot,
		AttemptToken: lease.token, LeaseRevision: lease.revision,
		SourceID: f.sourceID, SourceGeneration: f.sourceGen, ServerUUID: f.sourceUUID,
		ThreadID: 78, HolderFenced: true, ObservedInactive: true,
		Method: ObserverProcesslist,
	}
	for _, bad := range []time.Time{time.Now().Add(time.Hour), time.Now().Add(-time.Hour)} {
		ev := base
		ev.ObservedAt = bad
		if _, err := f.control.ConfirmTerminated(ctx, lease, ev); err == nil {
			t.Fatalf("observed_at=%v must be rejected by bounded window", bad)
		}
	}
}

// TestPG9AuditUnavailableNeverPersists verifies a Finalize request with
// CodeAuditUnavailable is rejected without writing any terminal audit/outbox
// and leaves the started attempt for interrupted recovery.
func TestPG9AuditUnavailableNeverPersists(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	inv := f.sealInvocation(t, "dddddddd-0000-0000-0000-000000000001", "evt-pg9-audit")
	attempt, err := f.control.BeginAttempt(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.Finalize(ctx, attempt, nil, FinalizationCandidate{
		Code: CodeAuditUnavailable, Stage: StageStarted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 9}, FailureRPC: map[Code][]byte{},
	}); err == nil || CodeOf(err) != CodeAuditUnavailable {
		t.Fatalf("audit unavailable finalize must fail AUDIT_UNAVAILABLE, got %v", err)
	}
	if status := pgAuditStatus(t, f, inv.QueryID()); status != "started" {
		t.Fatalf("audit status=%q want started (never audit_unavailable persisted)", status)
	}
	var outbox int
	if err := f.admin.QueryRow(`SELECT count(*) FROM business_data_usage_outbox WHERE query_id=$1`,
		inv.QueryID()).Scan(&outbox); err != nil {
		t.Fatal(err)
	}
	if outbox != 0 {
		t.Fatalf("audit unavailable must not write outbox, got %d", outbox)
	}
}
