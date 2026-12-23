package businessdata

import (
	"context"
	"testing"
	"time"
)

// Exercise receipt issuance by the real driver-backed adapter, independently
// of the PG executor's synthetic MySQL session. Setup, timeout and EXPLAIN
// must not issue it; an acknowledged business SELECT issues the exact binding.
func TestSyntheticMySQLBusinessSQLDispatchReceipt(t *testing.T) {
	addr, _, _, _, _, _, _, _ := syntheticMySQLConfig(t)
	ctx := context.Background()
	provider := NewMySQLSessionProvider(time.Now)
	defer func() { _ = provider.Close() }()
	session, err := provider.Open(ctx, mysqlEndpoint(addr), mysqlSecret(), 1000)
	if err != nil {
		t.Fatalf("open synthetic receipt session: %v", errCodeOnly(err))
	}
	raw := session.(*mysqlExecSession)
	defer func() { _ = raw.Release() }()
	if _, issued := raw.BusinessSQLSentReceipt(); issued {
		t.Fatal("session setup issued business SQL receipt")
	}
	binding := SQLLaunchBinding{queryID: "synthetic-receipt", token: "synthetic-token", nonce: "synthetic-nonce"}
	var receipt SQLDispatchReceipt
	calls := 0
	raw.ArmBusinessSQLDispatch(binding, func(r SQLDispatchReceipt) { receipt = r; calls++ })
	if err := raw.ArmTimeout(ctx, 900); err != nil {
		t.Fatal(errCodeOnly(err))
	}
	if _, err := raw.Explain(ctx, "EXPLAIN FORMAT=JSON SELECT 1", nil); err != nil {
		t.Fatal(errCodeOnly(err))
	}
	if calls != 0 {
		t.Fatal("timeout/EXPLAIN issued business SQL receipt")
	}
	rows, err := raw.Query(ctx, "SELECT 1", nil)
	if err != nil {
		t.Fatal(errCodeOnly(err))
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !receipt.issued || receipt.queryID != binding.queryID ||
		receipt.token != binding.token || receipt.nonce != binding.nonce {
		t.Fatalf("adapter did not issue exactly one bound receipt: calls=%d issued=%v", calls, receipt.issued)
	}
	rows, err = raw.Query(ctx, "SELECT 1", nil)
	if err != nil {
		t.Fatal(errCodeOnly(err))
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("adapter reused an already consumed dispatch binding")
	}
}
