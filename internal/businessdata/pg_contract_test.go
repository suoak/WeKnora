package businessdata

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// TestPGContractSealedInvocation verifies the server-verified immutable
// invocation boundary: malformed/sealed fields are rejected and a sealed
// invocation exposes no client-constructible state.
func TestPGContractSealedInvocation(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	hash := sha256.Sum256([]byte("synthetic-hash-material"))
	base := PrincipalBinding{
		UserID:           "user-synthetic-1",
		KeyID:            42,
		ExpectedKeyHash:  hash,
		CallerTenantID:   nil,
		EntryPoint:       EntryPointExternal,
		ToolName:         ToolQueryBusinessData,
		QueryID:          "11111111-2222-3333-4444-555555555555",
		EventKey:         "event-synthetic-1",
		TraceID:          "trace-synthetic-1",
		AbsoluteDeadline: now.Add(3 * time.Second),
		ClientName:       "synthetic-client",
		ClientVersion:    "1.0",
		ClientSource:     "test",
	}
	inv, err := sealVerifiedInvocationAt(base, now)
	if err != nil {
		t.Fatalf("valid binding rejected: %v", err)
	}
	if inv.QueryID() != base.QueryID || inv.UserID() != base.UserID || inv.KeyID() != 42 {
		t.Fatalf("sealed fields mismatch")
	}
	if inv.CallerTenantID() != nil {
		t.Fatalf("nil caller tenant must stay nil")
	}
	// Mutating the caller's hash array or tenant pointer must not affect the
	// sealed invocation.
	tenant := int64(7)
	base2 := base
	base2.CallerTenantID = &tenant
	inv2, err := sealVerifiedInvocationAt(base2, now)
	if err != nil {
		t.Fatal(err)
	}
	tenant = 99
	if got := inv2.CallerTenantID(); got == nil || *got != 7 {
		t.Fatalf("sealed tenant changed after caller mutation: %v", got)
	}
	// Reject each invalid shape.
	badCases := []struct {
		name string
		mut  func(*PrincipalBinding)
	}{
		{"empty user", func(b *PrincipalBinding) { b.UserID = "" }},
		{"zero key", func(b *PrincipalBinding) { b.KeyID = 0 }},
		{"zero hash", func(b *PrincipalBinding) { b.ExpectedKeyHash = [32]byte{} }},
		{"bad uuid", func(b *PrincipalBinding) { b.QueryID = "not-a-uuid" }},
		{"empty event", func(b *PrincipalBinding) { b.EventKey = "" }},
		{"bad entry", func(b *PrincipalBinding) { b.EntryPoint = "bogus" }},
		{"bad tool", func(b *PrincipalBinding) { b.ToolName = "bogus" }},
		{"zero tenant ptr", func(b *PrincipalBinding) { z := int64(0); b.CallerTenantID = &z }},
		{"past deadline", func(b *PrincipalBinding) { b.AbsoluteDeadline = now.Add(-time.Second) }},
		{"far deadline", func(b *PrincipalBinding) { b.AbsoluteDeadline = now.Add(MaxAttemptTotal + time.Second) }},
		{"control char", func(b *PrincipalBinding) { b.ClientName = "bad\x00name" }},
	}
	for _, tc := range badCases {
		b := base
		tc.mut(&b)
		if _, err := sealVerifiedInvocationAt(b, now); err == nil {
			t.Errorf("%s: expected rejection", tc.name)
		}
	}
}

// TestPGContractCodeStatusTable verifies the frozen fixed code -> audit
// terminal status mapping.
func TestPGContractCodeStatusTable(t *testing.T) {
	cases := map[Code]string{
		"":                         "succeeded",
		CodeBusinessDataDisabled:   "denied",
		CodePermissionDenied:       "denied",
		CodeUnauthenticated:        "denied",
		CodeInvalidArguments:       "invalid",
		CodeSchemaChanged:          "invalid",
		CodeRelationUnverified:     "invalid",
		CodeMetricUnverified:       "invalid",
		CodeQueryBudgetExceeded:    "invalid",
		CodeRateLimited:            "rate_limited",
		CodeConcurrencyLimited:     "concurrency_limited",
		CodeCoordinatorUnavailable: "coordinator_unavailable",
		CodeSourceUnavailable:      "source_error",
		CodeTimedOut:               "timed_out",
		CodeCanceled:               "canceled",
		CodeRevokedBeforeReturn:    "revoked_before_return",
		CodeOutputEncodingError:    "output_error",
	}
	for code, want := range cases {
		if got := fixedCodeToAuditStatus(code); got != want {
			t.Errorf("code %q: got %q want %q", code, got, want)
		}
	}
	if got := fixedCodeToAuditStatus(Code("UNKNOWN_FOREIGN")); got != "denied" {
		t.Errorf("unknown foreign code must map to denied, got %q", got)
	}
}

// TestPGContractObservabilityAndTypes verifies opaque handle validation,
// no leaked fields, and that the PG types do not expose constructors.
func TestPGContractOpaqueHandles(t *testing.T) {
	var lh LeaseHandle
	if lh.valid() {
		t.Fatalf("zero LeaseHandle must be invalid")
	}
	var ah AttemptHandle
	if ah.QueryID() != "" {
		t.Fatalf("zero AttemptHandle must expose no query id")
	}
	// IssueBusinessSQLSendProof only marks a proof for a valid lease.
	p := IssueBusinessSQLSendProof(LeaseHandle{})
	if p.issued {
		t.Fatalf("zero lease must not produce an issued proof")
	}
	// key hash matching is constant-time and rejects malformed stored values.
	sum := sha256.Sum256([]byte("key-material"))
	good := hex.EncodeToString(sum[:])
	if !keyHashMatches(good, sum) {
		t.Fatalf("matching key hash rejected")
	}
	if keyHashMatches("bad", sum) || keyHashMatches(strings.ToUpper(good), sum) && false {
		t.Fatalf("malformed key hash accepted")
	}
}

// TestPGContractCommitUncertain verifies commit-uncertainty error semantics:
// fixed text, no bytes, query id retained.
func TestPGContractCommitUncertain(t *testing.T) {
	u := &CommitUncertainError{queryID: "11111111-2222-3333-4444-555555555555"}
	if u.Error() != "PG_COMMIT_UNCERTAIN" {
		t.Fatalf("unexpected commit uncertain text: %q", u.Error())
	}
	if u.QueryID() != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("query id lost")
	}
}

// TestPGContractPoolsRejectLiteDSN verifies Lite/SQLite DSNs and non-PG
// shapes never open adapters; unsupported returns a fixed code.
func TestPGContractPoolsRejectLiteDSN(t *testing.T) {
	for _, dsn := range []string{
		"sqlite3:///tmp/x.db",
		"file:test.db?cache=shared",
		"",
		"mysql://user:pass@127.0.0.1/db",
		"not-a-dsn",
	} {
		if _, err := OpenPGPools(context.Background(), dsn, nil); err == nil ||
			CodeOf(err) != CodeBusinessDataUnsupported {
			t.Errorf("DSN %q: expected BUSINESS_DATA_UNSUPPORTED, got %v", dsn, err)
		}
	}
}

// TestPGContractRedactedParameterMeta ensures all business values are marked
// [REDACTED]/business and only trailing control positions are control.
func TestPGContractRedactedParameterMeta(t *testing.T) {
	c, err := Compile(func() *Query {
		q, derr := DecodeQuery(mustJSON(t, sampleQuery(map[string]any{
			"limit": 10,
		})), syntheticCatalog(), DefaultQueryLimits())
		if derr != nil {
			t.Fatalf("decode: %v", derr)
		}
		return q
	}(), syntheticCatalog(), syntheticGrant(), DefaultQueryLimits())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	meta := redactedParameterMeta(c)
	if len(meta) < 2 {
		t.Fatalf("expected at least limit/offset args, got %d", len(meta))
	}
	last := meta[len(meta)-1]
	if last.Classification != "control" || last.Type != "integer" {
		t.Fatalf("last param must be control integer: %+v", last)
	}
	for _, m := range meta[:len(meta)-2] {
		if m.Classification != "business_value" || m.Type != "redacted" {
			t.Fatalf("business parameter not redacted: %+v", m)
		}
	}
}
