package businessdata

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Real two-OS-process tests. The test binary re-execs itself as an
// independent OS process; goroutines are not counted. The child communicates
// over stdout only with fixed codes/ids (never credentials or SQL results).

const envPGHelperMode = "BUSINESSDATA_PG_HELPER_MODE"

type pgHelperConfig struct {
	DSN       string `json:"dsn"`
	UserID    string `json:"user_id"`
	KeyID     int64  `json:"key_id"`
	KeyHash   string `json:"key_hash"`
	QueryID   string `json:"query_id"`
	EventKey  string `json:"event_key"`
	SourceID  string `json:"source_id"`
	SourceGen int64  `json:"source_gen"`
	Catalog   int64  `json:"catalog"`
	Grant     int64  `json:"grant"`
	Policy    int64  `json:"policy"`
	HoldMS    int    `json:"hold_ms"`
	ExitAfter bool   `json:"exit_after"`
}

// TestPGHelperProcess is the child entry point; it is skipped unless
// BUSINESSDATA_PG_HELPER_MODE=1.
func TestPGHelperProcess(t *testing.T) {
	if os.Getenv(envPGHelperMode) != "1" {
		t.Skip("helper process entry point")
	}
	cfgRaw := os.Getenv("BUSINESSDATA_PG_HELPER_CFG")
	var cfg pgHelperConfig
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		fmt.Println("RESULT:CONFIG_ERROR")
		return
	}
	hash, err := hex.DecodeString(cfg.KeyHash)
	if err != nil {
		fmt.Println("RESULT:CONFIG_ERROR")
		return
	}
	var expected [32]byte
	copy(expected[:], hash)
	pools, err := OpenPGPools(context.Background(), cfg.DSN, nil)
	if err != nil {
		fmt.Println("RESULT:POOL_ERROR")
		return
	}
	defer func() { _ = pools.Close() }()
	control, err := NewPGBeginAdmission(pools, "instance-helper", nil, nil)
	if err != nil {
		fmt.Println("RESULT:CONTROL_ERROR")
		return
	}
	inv, err := SealVerifiedInvocation(PrincipalBinding{
		UserID: cfg.UserID, KeyID: cfg.KeyID, ExpectedKeyHash: expected,
		EntryPoint: EntryPointExternal, ToolName: ToolQueryBusinessData,
		QueryID: cfg.QueryID, EventKey: cfg.EventKey, TraceID: "trace-" + cfg.QueryID,
		AbsoluteDeadline: time.Now().Add(4 * time.Second),
	})
	if err != nil {
		fmt.Println("RESULT:SEAL_ERROR")
		return
	}
	ctx := context.Background()
	attempt, err := control.BeginAttempt(ctx, inv)
	if err != nil {
		fmt.Println("RESULT:BEGIN_ERROR:" + CodeOf(err))
		return
	}
	in := AdmissionInput{
		SourceID: cfg.SourceID, TableID: "sample_table",
		CatalogVersion: cfg.Catalog, SourceVersion: cfg.SourceGen,
		GrantVersion: cfg.Grant, PolicyVersion: cfg.Policy,
		References: []Reference{
			{Use: UseQuery, TableID: "sample_table", Position: "table"},
			{Use: UseProject, TableID: "sample_table", FieldID: "id", Position: "select"},
		},
	}
	lease, err := control.AdmitExecution(ctx, attempt, in)
	if err != nil {
		fmt.Println("RESULT:ADMIT_ERROR:" + string(CodeOf(err)))
		return
	}
	fmt.Println("RESULT:ADMITTED:" + lease.queryID)
	if cfg.ExitAfter {
		// Simulate abrupt process death while holding the lease.
		os.Exit(0)
	}
	if cfg.HoldMS > 0 {
		time.Sleep(time.Duration(cfg.HoldMS) * time.Millisecond)
	}
	// Finalize as not-dispatched cancel so quota is released cleanly.
	res, err := control.Finalize(ctx, attempt, &lease, FinalizationCandidate{
		Code: CodeCanceled, Stage: StageAdmitted, Disposition: LeaseDispositionTerminal,
		RequestID: RequestID{Int: 1}, FailureRPC: map[Code][]byte{},
	})
	if err != nil {
		fmt.Println("RESULT:FINALIZE_ERROR:" + string(CodeOf(err)))
		return
	}
	fmt.Println("RESULT:FINALIZED:" + res.Status)
}

func spawnPGHelper(t *testing.T, cfg pgHelperConfig) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal cfg: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestPGHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		envPGHelperMode+"=1",
		"BUSINESSDATA_PG_HELPER_CFG="+string(raw),
	)
	return cmd
}

func runPGHelper(t *testing.T, cfg pgHelperConfig) string {
	t.Helper()
	cmd := spawnPGHelper(t, cfg)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper process failed: %v output=%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "RESULT:") {
			return line
		}
	}
	t.Fatalf("helper produced no RESULT line: %s", out)
	return ""
}

func helperConfigFromFixture(f *pgFixture, userID string, keyID int64, qid, ekey string) pgHelperConfig {
	return pgHelperConfig{
		DSN: f.dsn, UserID: userID, KeyID: keyID, KeyHash: f.keyHash,
		QueryID: qid, EventKey: ekey, SourceID: f.sourceID,
		SourceGen: f.sourceGen, Catalog: f.catalogVer, Grant: f.grantVer, Policy: f.policyVer,
	}
}

// PG1 two-process: parent and child admit concurrently; an abrupt child exit
// leaves its lease counted; a third admission hits global concurrency cap
// after the rolling window; the killed lease persists without TTL release.
func TestPGTwoProcessAdmissionAndCrashLease(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	// Seed a second user/key for the child process.
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO users (id, username, email, is_active, is_system_admin)
VALUES ('user-synthetic-2','syn2','syn2@example.invalid',true,true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO tenant_api_keys (id, owner_user_id, scope_type, name, key_hash)
VALUES (43,'user-synthetic-2','user_mcp','syn2',
		'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_grants (grant_id, source_id,
		user_id, table_id, actions, version)
VALUES ('dddddddd-dddd-dddd-dddd-dddddddddddd',$1,'user-synthetic-2','sample_table',
		'{"discover":true,"schema":true,"query":true}'::jsonb,7)
ON CONFLICT (source_id, user_id, table_id) DO NOTHING`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_field_grants (grant_id,
		source_id, table_id, field_id, discover, schema, project, filter, "order", "group", "join", aggregate_ops)
VALUES ('dddddddd-dddd-dddd-dddd-dddddddddddd',$1,'sample_table','id',true,true,true,true,true,true,
		true,'["count","min","max"]'::jsonb)`, f.sourceID); err != nil {
		t.Fatal(err)
	}

	// Child process B admits as user2, then exits abruptly without finalizing.
	childCfg := helperConfigFromFixture(f, "user-synthetic-2", 43,
		"aaaaaaaa-0000-0000-0000-000000000001", "evt-2p-child")
	childCfg.KeyHash = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	childCfg.ExitAfter = true
	childLine := runPGHelper(t, childCfg)
	if !strings.HasPrefix(childLine, "RESULT:ADMITTED:") {
		t.Fatalf("child expected ADMITTED, got %s", childLine)
	}
	// Child is gone. Its lease must still be active (crash does not release).
	var active int
	if err := f.admin.QueryRowContext(ctx,
		`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("crashed child lease must persist active, got %d", active)
	}
	// Parent (process A) admits user1: active=2.
	invA := f.sealInvocation(t, "aaaaaaaa-0000-0000-0000-000000000002", "evt-2p-parent")
	attemptA, err := f.control.BeginAttempt(ctx, invA)
	if err != nil {
		t.Fatal(err)
	}
	leaseA, err := f.control.AdmitExecution(ctx, attemptA, f.admissionInput())
	if err != nil {
		t.Fatalf("parent admit: %v", err)
	}
	_ = leaseA
	// Wait past the 1s rolling admission window so the next denial is the
	// concurrency limit rather than rate limiting.
	time.Sleep(1100 * time.Millisecond)

	// Third user (user3) attempts while 2 leases remain active: allowed
	// (active=3).
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO users (id, username, email, is_active, is_system_admin)
VALUES ('user-synthetic-3','syn3','syn3@example.invalid',true,true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO tenant_api_keys (id, owner_user_id, scope_type, name, key_hash)
VALUES (44,'user-synthetic-3','user_mcp','syn3',
		'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_grants (grant_id, source_id,
		user_id, table_id, actions, version)
VALUES ('ffffffff-ffff-ffff-ffff-ffffffffffff',$1,'user-synthetic-3','sample_table',
		'{"discover":true,"schema":true,"query":true}'::jsonb,7)`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_field_grants (grant_id,
		source_id, table_id, field_id, discover, schema, project, filter, "order", "group", "join", aggregate_ops)
VALUES ('ffffffff-ffff-ffff-ffff-ffffffffffff',$1,'sample_table','id',true,true,true,true,true,true,
		true,'["count","min","max"]'::jsonb)`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	// Child process C admits user3: active becomes 3.
	childCfg3 := helperConfigFromFixture(f, "user-synthetic-3", 44,
		"aaaaaaaa-0000-0000-0000-000000000003", "evt-2p-child3")
	childCfg3.KeyHash = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	childCfg3.HoldMS = 3000
	childCfg3.ExitAfter = false
	// Use async spawn so the lease stays active while we probe the 4th.
	cmd3 := spawnPGHelper(t, childCfg3)
	if err := cmd3.Start(); err != nil {
		t.Fatalf("start child3: %v", err)
	}
	t.Cleanup(func() { _ = cmd3.Process.Kill(); _, _ = cmd3.Process.Wait() })
	deadline := time.Now().Add(4 * time.Second)
	for {
		if err := f.admin.QueryRowContext(ctx,
			`SELECT count(*) FROM business_data_query_leases WHERE terminal_at IS NULL`).Scan(&active); err != nil {
			t.Fatal(err)
		}
		if active >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child3 never admitted; active=%d", active)
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Fourth user4 admission: global active cap 3 reached -> concurrency limited.
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO users (id, username, email, is_active, is_system_admin)
VALUES ('user-synthetic-4','syn4','syn4@example.invalid',true,true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO tenant_api_keys (id, owner_user_id, scope_type, name, key_hash)
VALUES (45,'user-synthetic-4','user_mcp','syn4',
		'1212121212121212121212121212121212121212121212121212121212121212')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_grants (grant_id, source_id,
		user_id, table_id, actions, version)
VALUES ('abababab-abab-abab-abab-abababababab',$1,'user-synthetic-4','sample_table',
		'{"discover":true,"schema":true,"query":true}'::jsonb,7)`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO business_data_field_grants (grant_id,
		source_id, table_id, field_id, discover, schema, project, filter, "order", "group", "join", aggregate_ops)
VALUES ('abababab-abab-abab-abab-abababababab',$1,'sample_table','id',true,true,true,true,true,true,
		true,'["count","min","max"]'::jsonb)`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	// Ensure the rolling 1s admission window has passed so only active leases block.
	time.Sleep(1100 * time.Millisecond)
	hash4, _ := hex.DecodeString("1212121212121212121212121212121212121212121212121212121212121212")
	var expected4 [32]byte
	copy(expected4[:], hash4)
	inv4, err := SealVerifiedInvocation(PrincipalBinding{
		UserID: "user-synthetic-4", KeyID: 45, ExpectedKeyHash: expected4,
		EntryPoint: EntryPointExternal, ToolName: ToolQueryBusinessData,
		QueryID: "aaaaaaaa-0000-0000-0000-000000000004", EventKey: "evt-2p-parent4",
		TraceID: "trace-4", AbsoluteDeadline: time.Now().Add(4 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt4, err := f.control.BeginAttempt(ctx, inv4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.AdmitExecution(ctx, attempt4, f.admissionInput()); CodeOf(err) != CodeConcurrencyLimited {
		t.Fatalf("4th admission expected CONCURRENCY_LIMITED, got %v", err)
	}
}
