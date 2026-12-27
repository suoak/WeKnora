package businessdata

import (
	"context"
	"testing"
)

func TestRuntimeTrustedSourceScopeEnabledWithoutApproval(t *testing.T) {
	pools, mock := reviewPools(t)
	opened := 0
	runtime, err := buildRuntimeAssembly(context.Background(), RuntimeAssemblyConfig{
		Assembly: AssemblyConfig{
			PersonalMCPEnabled: true, BusinessFamilyConfigured: true, IdentityAvailable: true,
		},
		PGDSN: "postgres://synthetic@127.0.0.1:1/synthetic", InstanceID: "synthetic",
		SourceID: "source-synthetic-1", SystemKey: testCredentialKey(),
	}, func(context.Context, string, NowFunc) (*PGPools, error) {
		opened++
		return pools, nil
	})
	if err != nil || opened != 1 || !runtime.Enabled() {
		t.Fatal("enabled assembly did not build the actual runtime")
	}
	// The fixture owns its pools; the real assembly still owns the session provider.
	t.Cleanup(func() {
		if err := runtime.Sessions.Close(); err != nil {
			t.Errorf("close sessions: %v", err)
		}
	})
	if pools.sourceBoundary == nil || pools.sourceBoundary.scope != nil {
		t.Fatal("enabled assembly failed to install the unbound boundary")
	}
	reviewUnboundAdminAllow(t, runtime.Pools, mock)
	_, row, _ := syntheticSourceScope(t)
	for _, operation := range []string{"source", "catalog", "resolver"} {
		t.Run(operation, func(t *testing.T) {
			reviewTx(mock)
			if operation != "resolver" {
				reviewSource(mock, row)
			}
			mock.ExpectRollback()
			switch operation {
			case "source":
				endpoint, err := runtime.Configs.ApprovedSource(context.Background(), row.SourceID)
				if CodeOf(err) != CodeSourceUnavailable || endpoint.SourceID != "" {
					t.Fatal("unapproved assembly exposed an endpoint")
				}
			case "catalog":
				catalog, err := runtime.Catalog.Load(context.Background(), row.SourceID)
				if CodeOf(err) != CodeSourceUnavailable || len(catalog.Tables) != 0 {
					t.Fatal("unapproved assembly exposed a catalog")
				}
			case "resolver":
				material, err := runtime.Resolver.ResolveCredential(context.Background(), row.SourceID, "key", 1)
				if CodeOf(err) != CodeSourceUnavailable || material.Username != "" || material.Password != "" {
					t.Fatal("unapproved assembly exposed credentials")
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
