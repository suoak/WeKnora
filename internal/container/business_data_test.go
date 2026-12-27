package container

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"go.uber.org/dig"
)

func TestBusinessDataDisabledDoesNotBuildOrReadKey(t *testing.T) {
	for _, cfg := range []*config.Config{
		nil,
		{},
		{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
		{PersonalMCP: &config.PersonalMCPConfig{BusinessData: &config.BusinessDataConfig{Enabled: true}}},
	} {
		keyCalls, buildCalls := 0, 0
		r, err := buildBusinessDataRuntime(cfg, nil, nil, nil, nil, func() []byte {
			keyCalls++
			return nil
		}, func(context.Context, businessdata.RuntimeAssemblyConfig) (*businessdata.RuntimeAssembly, error) {
			buildCalls++
			return nil, nil
		})
		require.NoError(t, err)
		require.False(t, r.Enabled())
		require.Zero(t, keyCalls)
		require.Zero(t, buildCalls)
		require.Nil(t, r.Assembly)
		require.Nil(t, r.cancel)
		require.NoError(t, r.Close())
		require.NoError(t, r.Close())
	}
}

func TestBusinessDataCloseCancelsAndJoinsMaintenance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &BusinessDataRuntime{cancel: cancel}
	started, stopped := make(chan struct{}), make(chan struct{})
	r.startMaintenance(ctx, time.Millisecond, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopped)
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not start")
	}
	require.NoError(t, r.Close())
	select {
	case <-stopped:
	default:
		t.Fatal("close returned before maintenance stopped")
	}
	require.NoError(t, r.Close())
	canceled, cancelWait := context.WithCancel(context.Background())
	cancelWait()
	require.NoError(t, r.CloseWithin(canceled, time.Second), "completed shutdown wins over cancelled waiter")
}

func TestBusinessDataCloseBoundsUncooperativeMaintenance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &BusinessDataRuntime{cancel: cancel, Assembly: &businessdata.RuntimeAssembly{}}
	started, release := make(chan struct{}), make(chan struct{})
	r.startMaintenance(ctx, time.Millisecond, func(context.Context) {
		close(started)
		<-release // Deliberately ignores cancellation, like a broken downstream.
	})
	<-started
	t.Cleanup(func() { close(release); require.NoError(t, r.Close()) })
	start := time.Now()
	err := r.CloseWithin(context.Background(), 20*time.Millisecond)
	require.EqualError(t, err, "business data shutdown incomplete")
	require.Less(t, time.Since(start), time.Second)
	select {
	case <-r.closed:
		t.Fatal("runtime released while maintenance was still using it")
	default:
	}
	canceled, cancelWait := context.WithCancel(context.Background())
	cancelWait()
	require.EqualError(t, r.CloseWithin(canceled, time.Second), "business data shutdown incomplete")
}

func TestBusinessDataMaintenancePanicIsContained(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &BusinessDataRuntime{cancel: cancel}
	started := make(chan struct{})
	r.startMaintenance(ctx, time.Millisecond, func(context.Context) { close(started); panic("secret-canary") })
	<-started
	require.NoError(t, r.Close())
}

func TestBusinessDataUsageRejectsInvalidAttribution(t *testing.T) {
	for _, p := range []businessdata.OutboxProjection{
		{}, {PrincipalType: "user", PrincipalID: "reader", APIKeyID: -1},
	} {
		require.Error(t, (businessUsageSink{}).RecordBusinessUsage(context.Background(), p))
	}
}

type (
	businessTestKeys  struct{ interfaces.TenantAPIKeyService }
	businessTestUsers struct{ interfaces.UserService }
	businessTestUsage struct {
		interfaces.UsageAnalyticsService
		ctx    context.Context
		report types.MCPUsageReport
	}
)

func (u *businessTestUsage) RecordInboundMCP(ctx context.Context, report types.MCPUsageReport) error {
	u.ctx, u.report = ctx, report
	return nil
}

func TestBusinessDataEnabledWiringAndFailureRedaction(t *testing.T) {
	cfg := &config.Config{PersonalMCP: &config.PersonalMCPConfig{
		Enabled: true, BusinessData: &config.BusinessDataConfig{
			Enabled: true, PGDSN: "postgres://user:secret-canary@localhost/test",
			InstanceID: "instance", SourceID: "source",
			TrustedSourceScopeFile:   filepath.Join(t.TempDir(), "approval.json"),
			TrustedSourceScopeSHA256: strings.Repeat("1", 64),
			OutboxIntervalSeconds:    3600, CleanupIntervalSeconds: 3600,
			OutboxBatchSize: 100, CleanupBatchSize: 100, RetainDays: 90,
		},
	}}
	keys, users, usage := &businessTestKeys{}, &businessTestUsers{}, &businessTestUsage{}
	keyCalls := 0
	key := func() []byte { keyCalls++; return make([]byte, 32) }
	cleaner := NewResourceCleaner()
	r, err := buildBusinessDataRuntime(cfg, keys, users, businessUsageSink{usage}, cleaner, key,
		func(_ context.Context, c businessdata.RuntimeAssemblyConfig) (*businessdata.RuntimeAssembly, error) {
			require.Equal(t, cfg.PersonalMCP.BusinessData.TrustedSourceScopeFile, c.SourceScopeFile)
			require.Equal(t, cfg.PersonalMCP.BusinessData.TrustedSourceScopeSHA256, c.SourceScopeSHA256)
			require.Zero(t, keyCalls)
			require.Len(t, c.SystemKeyFunc(), 32)
			require.NotNil(t, c.Identity)
			control := &businessdata.PGBeginAdmission{}
			return &businessdata.RuntimeAssembly{Control: control, Service: businessdata.NewService(c.Assembly,
				businessdata.ServiceDependencies{
					Control: control, Metadata: &businessdata.MetadataExecutor{Control: control},
					SourceID: c.SourceID, Identity: c.Identity,
				})}, nil
		})
	require.NoError(t, err)
	require.True(t, r.Enabled())
	require.Equal(t, 1, keyCalls)
	require.Len(t, cleaner.(*ResourceCleaner).cleanups, 1)
	require.Empty(t, cleaner.Cleanup(context.Background()))
	require.NoError(t, r.Close())
	_, err = buildBusinessDataRuntime(cfg, keys, users, businessUsageSink{usage}, cleaner, key,
		func(context.Context, businessdata.RuntimeAssemblyConfig) (*businessdata.RuntimeAssembly, error) {
			return nil, errors.New("secret-canary")
		})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret-canary")
}

func TestBusinessDataUsageUsesCommittedAttribution(t *testing.T) {
	u := &businessTestUsage{}
	tenant := int64(7)
	p := businessdata.OutboxProjection{
		PrincipalType: "user", PrincipalID: "reader", APIKeyID: 9,
		CallerTenantID: &tenant, EntryPoint: "external", ToolName: "query_business_data", EventKey: "bd:event",
	}
	//nolint:staticcheck // Deliberately verify the nil-context attribution fallback.
	require.NoError(t, (businessUsageSink{u}).RecordBusinessUsage(nil, p))
	require.Equal(t, uint64(7), types.CallerFromContext(u.ctx).TenantID)
	principal, ok := types.PrincipalFromContext(u.ctx)
	require.True(t, ok)
	require.Equal(t, "reader", principal.ID)
	scope, ok := types.TenantAPIKeyScopeFromContext(u.ctx)
	require.True(t, ok)
	require.Equal(t, uint64(9), scope.KeyID)
	require.Equal(t, "go_personal", u.report.EntryPoint)
	require.Equal(t, p.EventKey, u.report.EventKey)
}

func TestBusinessDataContainerResolution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		business  *config.BusinessDataConfig
		wantError bool
		errorText string
	}{
		{name: "off"},
		{name: "on_missing_configuration", business: &config.BusinessDataConfig{
			Enabled: true, PGDSN: "postgres://user:secret-canary@localhost/test",
		}, wantError: true, errorText: "invalid personal_mcp.business_data configuration"},
		{name: "on_missing_system_key", business: &config.BusinessDataConfig{
			Enabled: true, PGDSN: "postgres://localhost/disposable", InstanceID: "instance", SourceID: "source",
			OutboxIntervalSeconds: 10, OutboxBatchSize: 100, CleanupIntervalSeconds: 3600,
			CleanupBatchSize: 100, RetainDays: 90,
		}, wantError: true, errorText: "business data runtime unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DB_DRIVER", "postgres")
			t.Setenv("SYSTEM_AES_KEY", "")
			c := dig.New()
			require.NoError(t, c.Provide(func() *config.Config {
				return &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true, BusinessData: tc.business}}
			}))
			require.NoError(t, c.Provide(func() interfaces.TenantAPIKeyService { return &businessTestKeys{} }))
			require.NoError(t, c.Provide(func() interfaces.UserService { return &businessTestUsers{} }))
			require.NoError(t, c.Provide(func() interfaces.UsageAnalyticsService { return &businessTestUsage{} }))
			require.NoError(t, c.Provide(NewResourceCleaner))
			require.NoError(t, c.Provide(provideBusinessDataRuntime))
			resolved := false
			err := c.Invoke(func(r *BusinessDataRuntime) { resolved = true; require.False(t, r.Enabled()) })
			if tc.wantError {
				require.Error(t, err)
				require.EqualError(t, dig.RootCause(err), tc.errorText)
				require.NotContains(t, err.Error(), "secret-canary")
				require.False(t, resolved)
			} else {
				require.NoError(t, err)
				require.True(t, resolved)
			}
		})
	}
}

func TestBusinessDataProviderRejectsUnsupportedAndMissingUsage(t *testing.T) {
	cfg := &config.Config{PersonalMCP: &config.PersonalMCPConfig{
		Enabled: true, BusinessData: &config.BusinessDataConfig{Enabled: true},
	}}
	t.Setenv("DB_DRIVER", "sqlite")
	_, err := provideBusinessDataRuntime(cfg, nil, nil, nil, nil)
	require.Equal(t, businessdata.CodeBusinessDataUnsupported, businessdata.CodeOf(err))
	t.Setenv("DB_DRIVER", "postgres")
	_, err = provideBusinessDataRuntime(cfg, nil, nil, nil, nil)
	require.EqualError(t, err, "business data usage unavailable")
	t.Setenv("DB_DRIVER", "sqlite")
	cfg.PersonalMCP.BusinessData.Enabled = false
	r, err := provideBusinessDataRuntime(cfg, nil, nil, nil, nil)
	require.NoError(t, err)
	require.False(t, r.Enabled())
}
