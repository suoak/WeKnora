package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ---- pure unit tests (always run) ----

func TestBusinessDataOutboxRetryDelay(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{attempts: 0, want: time.Minute},
		{attempts: 1, want: time.Minute},
		{attempts: 2, want: 5 * time.Minute},
		{attempts: 3, want: 15 * time.Minute},
		{attempts: 4, want: time.Hour},
		{attempts: 99, want: time.Hour},
	}
	for _, tc := range cases {
		if got := outboxRetryDelay(tc.attempts); got != tc.want {
			t.Fatalf("outboxRetryDelay(%d)=%v want %v", tc.attempts, got, tc.want)
		}
	}
}

func TestBusinessDataParseOutboxProjection(t *testing.T) {
	raw := `{"event_key":"bd-1","query_id":"aaaaaaaa-0000-0000-0000-000000000001",` +
		`"principal_type":"user","user_id":"u1","api_key_id":42,"entry_point":"external",` +
		`"tool_name":"query_business_data","status":"succeeded","success":true,` +
		`"latency_ms":12,"occurred_at":"2026-12-25T00:00:00Z"}`
	p, err := parseOutboxProjection("bd-1", "aaaaaaaa-0000-0000-0000-000000000001", raw)
	if err != nil || p.EventKey != "bd-1" || p.PrincipalID != "u1" || p.APIKeyID != 42 ||
		!p.Success || p.ToolName != "query_business_data" {
		t.Fatalf("parseOutboxProjection=%+v err=%v", p, err)
	}
	if _, err := parseOutboxProjection("bd-2", "aaaaaaaa-0000-0000-0000-000000000001", raw); err == nil {
		t.Fatal("event key mismatch must be rejected")
	}
	if _, err := parseOutboxProjection("bd-1", "aaaaaaaa-0000-0000-0000-000000000002", raw); err == nil {
		t.Fatal("query id mismatch must be rejected")
	}
	if _, err := parseOutboxProjection("bd-1", "aaaaaaaa-0000-0000-0000-000000000001", "{bad"); err == nil {
		t.Fatal("invalid JSON must be rejected")
	}
	unknown := `{"event_key":"bd-1","query_id":"aaaaaaaa-0000-0000-0000-000000000001",` +
		`"principal_type":"user","user_id":"u1","api_key_id":42,"entry_point":"external",` +
		`"tool_name":"query_business_data","status":"succeeded","success":true,` +
		`"latency_ms":12,"occurred_at":"2026-12-25T00:00:00Z","sql":"select 1"}`
	if _, err := parseOutboxProjection("bd-1", "aaaaaaaa-0000-0000-0000-000000000001", unknown); err == nil {
		t.Fatal("unknown projection fields must be rejected")
	}
	if _, err := parseOutboxProjection("bd-1", "aaaaaaaa-0000-0000-0000-000000000001", raw+" {}"); err == nil {
		t.Fatal("trailing JSON token must be rejected")
	}
}

func TestPGSourceLoadGrantInvalidInputs(t *testing.T) {
	ctx := context.Background()
	if _, err := NewPGSourceConfigs(nil).LoadGrant(ctx, "u1", "s1"); CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil control err=%v want COORDINATOR_UNAVAILABLE", err)
	}
	cfg := NewPGSourceConfigs(&PGBeginAdmission{})
	if _, err := cfg.LoadGrant(ctx, "", "s1"); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("empty user err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := cfg.LoadGrant(ctx, "u1", ""); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("empty source err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := cfg.LoadGrant(ctx, "u\x00", "s1"); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("control char err=%v want INVALID_ARGUMENTS", err)
	}
	if _, err := cfg.LoadGrant(ctx, string(make([]byte, 129)), "s1"); CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("oversized user err=%v want INVALID_ARGUMENTS", err)
	}
}

func TestPGMetadataOutboxDeliveryInvalidInputs(t *testing.T) {
	ctx := context.Background()
	_, err := (&PGBeginAdmission{}).DeliverOutbox(ctx, 10, &recordingOutboxSink{})
	if CodeOf(err) != CodeCoordinatorUnavailable {
		t.Fatalf("nil control err=%v want COORDINATOR_UNAVAILABLE", err)
	}
	_, err = (&PGBeginAdmission{}).DeliverOutbox(ctx, 0, &recordingOutboxSink{})
	if CodeOf(err) != CodeInvalidArguments {
		t.Fatalf("zero limit err=%v want INVALID_ARGUMENTS", err)
	}
}

// ---- PG-backed tests (run in the synthetic PostgreSQL CI workflow) ----

type recordingOutboxSink struct {
	got       []OutboxProjection
	failEvent map[string]bool
}

func (s *recordingOutboxSink) RecordBusinessUsage(_ context.Context, p OutboxProjection) error {
	s.got = append(s.got, p)
	if s.failEvent[p.EventKey] {
		return errors.New("synthetic sink failure")
	}
	return nil
}

func TestPGSourceLoadGrant(t *testing.T) {
	pgTestDSN(t)
	f := newPGFixture(t)
	ctx := context.Background()
	configs := NewPGSourceConfigs(f.control)

	grant, err := configs.LoadGrant(ctx, f.userID, f.sourceID)
	if err != nil {
		t.Fatalf("LoadGrant: %v", err)
	}
	if grant.UserID != f.userID || grant.SourceID != f.sourceID || !grant.SourceEnabled ||
		grant.CatalogVersion != f.catalogVer || grant.SourceVersion != f.sourceGen ||
		grant.GrantVersion != f.grantVer {
		t.Fatalf("grant snapshot mismatch: %+v", grant)
	}
	tg, ok := grant.Tables["sample_table"]
	if !ok || !tg.Actions.Discover || !tg.Actions.Schema || !tg.Actions.Query || !tg.Actions.CountRows {
		t.Fatalf("sample_table grant actions wrong: %+v", tg)
	}
	fg, ok := tg.Fields["id"]
	if !ok || !fg.Discover || !fg.Schema || !fg.Project || !fg.Filter || !fg.Order ||
		!fg.Group || !fg.Join || !fg.AggregateOp[AggCount] || !fg.AggregateOp[AggMin] ||
		!fg.AggregateOp[AggMax] {
		t.Fatalf("id field grant wrong: %+v", fg)
	}

	// A live platform administrator without grants receives an empty snapshot,
	// never a wildcard. Missing and non-admin owners are rejected before source
	// lookup, as asserted below.
	if _, err := f.admin.ExecContext(ctx, `INSERT INTO users
(id,username,email,is_active,is_system_admin) VALUES
('admin-without-grants','no-grants','no-grants@example.invalid',true,true)`); err != nil {
		t.Fatal(err)
	}
	empty, err := configs.LoadGrant(ctx, "admin-without-grants", f.sourceID)
	if err != nil {
		t.Fatalf("empty grant: %v", err)
	}
	if len(empty.Tables) != 0 || empty.GrantVersion != 0 || !empty.SourceEnabled {
		t.Fatalf("empty grant must have no tables/version: %+v", empty)
	}

	if _, err := f.admin.ExecContext(ctx, `INSERT INTO users
(id,username,email,is_active,is_system_admin,deleted_at) VALUES
('ordinary-owner','ordinary','ordinary@example.invalid',true,false,NULL),
('disabled-owner','disabled','disabled@example.invalid',false,true,NULL),
('deleted-owner','deleted','deleted@example.invalid',true,true,clock_timestamp())`); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"nonexistent-owner", "ordinary-owner", "disabled-owner", "deleted-owner"} {
		t.Run(owner, func(t *testing.T) {
			for _, source := range []string{f.sourceID, "nonexistent-source"} {
				denied, err := configs.LoadGrant(ctx, owner, source)
				if err == nil || CodeOf(err) != CodePermissionDenied || err.Error() != string(CodePermissionDenied) {
					t.Fatalf("owner denial must use the fixed public error: %v", err)
				}
				if denied.UserID != "" || denied.SourceID != "" || denied.SourceEnabled ||
					denied.CatalogVersion != 0 || denied.GrantVersion != 0 || denied.SourceVersion != 0 ||
					len(denied.Tables) != 0 {
					t.Fatalf("owner denial leaked source or grant state: %+v", denied)
				}
			}
		})
	}

	// Disabled and tombstoned sources fail closed before grant loading.
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET enabled=false WHERE source_id=$1`, f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.LoadGrant(ctx, f.userID, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("disabled source err=%v want SOURCE_UNAVAILABLE", err)
	}
	if _, err := f.admin.ExecContext(ctx,
		`UPDATE business_data_sources SET enabled=true, tombstone_at=clock_timestamp() WHERE source_id=$1`,
		f.sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := configs.LoadGrant(ctx, f.userID, f.sourceID); CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("tombstoned source err=%v want SOURCE_UNAVAILABLE", err)
	}
}

func TestPGMetadataOutboxDelivery(t *testing.T) {
	pgTestDSN(t)
	f := newPGFixture(t)
	ctx := context.Background()
	const q1 = "aaaaaaaa-1111-1111-1111-111111111111"
	const q2 = "aaaaaaaa-1111-1111-1111-111111111112"
	const q3 = "aaaaaaaa-1111-1111-1111-111111111113"
	const q4 = "aaaaaaaa-1111-1111-1111-111111111114"
	const q5 = "aaaaaaaa-1111-1111-1111-111111111115"
	projection := func(eventKey, queryID string) string {
		return `{"event_key":"` + eventKey + `","query_id":"` + queryID + `",` +
			`"principal_type":"user","user_id":"user-synthetic-1","api_key_id":42,` +
			`"entry_point":"external","tool_name":"query_business_data",` +
			`"status":"succeeded","success":true,"latency_ms":12,` +
			`"occurred_at":"2026-12-25T00:00:00Z"}`
	}
	insertOutbox := func(eventKey, queryID, state string, dueAgo time.Duration) {
		t.Helper()
		if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox
  (event_key, query_id, namespace, projection, state, attempts, next_attempt_at)
VALUES ($1, $2, 'business_data', $3::jsonb, $4, 0, clock_timestamp() - ($5::int * INTERVAL '1 second'))`,
			eventKey, queryID, projection(eventKey, queryID), state, int(dueAgo/time.Second)); err != nil {
			t.Fatalf("seed outbox %s: %v", eventKey, err)
		}
	}
	insertOutbox("evt-outbox-1", q1, "pending", 5*time.Second)
	insertOutbox("evt-outbox-2", q2, "pending", 4*time.Second)
	insertOutbox("evt-outbox-sent", q3, "sent", 0)
	insertOutbox("evt-outbox-conflict", q4, "conflicting", 0)
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox
  (event_key, query_id, namespace, projection, state, attempts, next_attempt_at)
VALUES ('evt-outbox-future', $1, 'business_data', $2::jsonb, 'pending', 0,
        clock_timestamp() + interval '10 minutes')`,
		q5, projection("evt-outbox-future", q5)); err != nil {
		t.Fatal(err)
	}

	sink := &recordingOutboxSink{failEvent: map[string]bool{"evt-outbox-2": true}}
	sent, err := f.control.DeliverOutbox(ctx, 10, sink)
	if err != nil {
		t.Fatalf("DeliverOutbox: %v", err)
	}
	if sent != 1 || len(sink.got) != 2 {
		t.Fatalf("first delivery sent=%d got=%d want 1/2", sent, len(sink.got))
	}
	byKey := map[string]OutboxProjection{}
	for _, p := range sink.got {
		byKey[p.EventKey] = p
	}
	if _, ok := byKey["evt-outbox-1"]; !ok {
		t.Fatal("evt-outbox-1 must be delivered")
	}
	if _, ok := byKey["evt-outbox-conflict"]; ok {
		t.Fatal("conflicting outbox row must never be sent")
	}
	if _, ok := byKey["evt-outbox-sent"]; ok {
		t.Fatal("already-sent outbox row must not be resent")
	}

	type rowState struct {
		state     string
		attempts  int
		lastCode  string
		delivered bool
		dueFuture bool
	}
	readState := func(eventKey string) rowState {
		t.Helper()
		var st rowState
		var deliveredAt *time.Time
		if err := f.admin.QueryRowContext(ctx, `
SELECT state, attempts, last_code, delivered_at,
       next_attempt_at > clock_timestamp()
FROM business_data_usage_outbox WHERE event_key=$1`, eventKey).
			Scan(&st.state, &st.attempts, &st.lastCode, &deliveredAt, &st.dueFuture); err != nil {
			t.Fatalf("read outbox %s: %v", eventKey, err)
		}
		st.delivered = deliveredAt != nil
		return st
	}
	st1 := readState("evt-outbox-1")
	if st1.state != "sent" || st1.attempts != 1 || !st1.delivered || st1.lastCode != "" {
		t.Fatalf("evt-outbox-1 state=%+v want sent attempts=1 delivered", st1)
	}
	st2 := readState("evt-outbox-2")
	if st2.state != "pending" || st2.attempts != 1 || st2.delivered || !st2.dueFuture ||
		st2.lastCode != outboxDeliveryFailCode {
		t.Fatalf("evt-outbox-2 state=%+v want pending attempts=1 future last_code", st2)
	}
	st3 := readState("evt-outbox-sent")
	if st3.state != "sent" || st3.attempts != 0 {
		t.Fatalf("evt-outbox-sent mutated: %+v", st3)
	}
	st4 := readState("evt-outbox-conflict")
	if st4.state != "conflicting" || st4.attempts != 0 {
		t.Fatalf("evt-outbox-conflict mutated: %+v", st4)
	}
	st5 := readState("evt-outbox-future")
	if st5.state != "pending" || st5.attempts != 0 {
		t.Fatalf("future row must not be claimed: %+v", st5)
	}

	// Immediate retry is a no-op: success is idempotent and the failed row is
	// not yet due.
	sink.failEvent = nil
	sent, err = f.control.DeliverOutbox(ctx, 10, sink)
	if err != nil || sent != 0 || len(sink.got) != 2 {
		t.Fatalf("immediate retry sent=%d got=%d err=%v want 0/2/nil", sent, len(sink.got), err)
	}
	// Make the failed row due again; the second attempt succeeds.
	if _, err := f.admin.ExecContext(ctx, `
UPDATE business_data_usage_outbox
SET next_attempt_at = clock_timestamp() - interval '1 second'
WHERE event_key = 'evt-outbox-2'`); err != nil {
		t.Fatal(err)
	}
	sent, err = f.control.DeliverOutbox(ctx, 10, sink)
	if err != nil || sent != 1 || len(sink.got) != 3 {
		t.Fatalf("retry delivery sent=%d got=%d err=%v want 1/3/nil", sent, len(sink.got), err)
	}
	st2 = readState("evt-outbox-2")
	if st2.state != "sent" || st2.attempts != 2 || !st2.delivered || st2.lastCode != "" {
		t.Fatalf("evt-outbox-2 retry state=%+v want sent attempts=2 delivered", st2)
	}

	// A malformed/mismatched stored projection never reaches the sink and is
	// retried with a bounded backoff, not silently dropped.
	const q6 = "aaaaaaaa-1111-1111-1111-111111111116"
	if _, err := f.admin.ExecContext(ctx, `
INSERT INTO business_data_usage_outbox
  (event_key, query_id, namespace, projection, state, attempts, next_attempt_at)
VALUES ('evt-outbox-bad', $1, 'business_data',
        '{"event_key":"different","query_id":"different"}'::jsonb, 'pending', 0,
        clock_timestamp() - interval '1 second')`, q6); err != nil {
		t.Fatal(err)
	}
	beforeBad := len(sink.got)
	if _, err := f.control.DeliverOutbox(ctx, 10, sink); err != nil {
		t.Fatalf("malformed row delivery: %v", err)
	}
	if len(sink.got) != beforeBad {
		t.Fatal("malformed projection must not reach sink")
	}
	bad := readState("evt-outbox-bad")
	if bad.state != "pending" || bad.attempts != 1 || !bad.dueFuture {
		t.Fatalf("malformed row state=%+v want pending attempts=1 future", bad)
	}
}
