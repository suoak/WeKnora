package businessdata

import (
	"context"
	"testing"
)

func TestPGMetadataPersonalNeutralAndCanceledAttempts(t *testing.T) {
	pgTestDSN(t)
	for _, tc := range []struct {
		name              string
		tool              ToolName
		invalid, canceled bool
		code              Code
	}{
		{"neutral", ToolUnknown, true, false, CodeInvalidArguments},
		{"bad_metadata", ToolGetTableSchema, true, false, CodeInvalidArguments},
		{"canceled", ToolListDataTables, false, true, CodeCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPGFixture(t)
			cfg := AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true}
			svc := NewService(cfg, ServiceDependencies{
				Control: f.control, Metadata: metadataExecutorFor(t, f), SourceID: f.sourceID,
				Identity: &assemblyFakeIdentity{identity: assemblyIdentityFor(t, f)},
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			result, err := svc.Call(ctx, ServiceCallInput{
				OpaqueBearer: "opaque", EntryPoint: EntryPointExternal,
				ToolName: tc.tool, InvalidRequest: tc.invalid, RequestID: RequestID{Int: 1},
			})
			fixed, ok := err.(*Error)
			if result != nil || !ok || fixed.Code != tc.code || !validQueryID(fixed.QueryID) {
				t.Fatalf("result=%v err=%v", result, err)
			}
			row := assemblyReadAudit(t, f, fixed.QueryID)
			if !row.ended.Valid || row.sqlStarted.Valid || row.sqlTemplate != "" {
				t.Fatal("denial not terminal or attempted SQL")
			}
			outbox, leases := assemblyOutboxAndLeaseCounts(t, f, fixed.QueryID)
			if outbox != 1 || leases != 0 {
				t.Fatalf("outbox=%d leases=%d", outbox, leases)
			}
		})
	}
}

func TestPGMetadataPersonalDeliveryIsSeparateAndIdempotent(t *testing.T) {
	f := newPGFixture(t)
	svc, _ := assemblyService(t, f, AssemblyConfig{PersonalMCPEnabled: true, BusinessFamilyConfigured: true}, nil)
	_, err := svc.Call(context.Background(), ServiceCallInput{
		OpaqueBearer: "opaque", EntryPoint: EntryPointExternal,
		ToolName: ToolUnknown, InvalidRequest: true, RequestID: RequestID{Int: 1},
	})
	fixed, ok := err.(*Error)
	if !ok || !validQueryID(fixed.QueryID) {
		t.Fatalf("denial err=%v", err)
	}
	if err := svc.RecordDelivery(context.Background(), fixed.QueryID, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordDelivery(context.Background(), fixed.QueryID, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordDelivery(context.Background(), fixed.QueryID, false); err == nil {
		t.Fatal("conflicting transport result overwritten")
	}
	var state string
	if err := f.admin.QueryRow(`SELECT delivery_state FROM business_data_query_logs WHERE query_id=$1`,
		fixed.QueryID).Scan(&state); err != nil || state != "sent" {
		t.Fatalf("delivery state=%s err=%v", state, err)
	}
	if assemblyLogCount(t, f) != 1 {
		t.Fatal("delivery replay fabricated execution")
	}
}

func TestPGMetadataPersonalCancelAfterBeginIsFinalized(t *testing.T) {
	f := newPGFixture(t)
	seedMetadataFixture(t, f)
	inv := sealMetadataInvocation(t, f, ToolListDataTables,
		"b0000000-0000-0000-0000-000000000098", "evt-cancel-before-dispatch")
	attempt, err := f.control.BeginAttempt(context.Background(), inv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := metadataExecutorFor(t, f).Execute(ctx, MetadataRequest{
		Attempt: attempt, Inv: inv,
		RequestID: RequestID{Int: 1}, SourceID: f.sourceID,
	})
	if result != nil || CodeOf(err) != CodeCanceled {
		t.Fatalf("result=%v err=%v", result, err)
	}
	row := assemblyReadAudit(t, f, inv.QueryID())
	if !row.ended.Valid || row.sqlStarted.Valid {
		t.Fatal("canceled started attempt was orphaned")
	}
}
