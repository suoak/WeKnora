package container

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
)

// BusinessDataRuntime owns the optional business family and its maintenance work.
type BusinessDataRuntime struct {
	Assembly *businessdata.RuntimeAssembly
	Identity *service.BusinessDataIdentityProvider
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	once     sync.Once
	err      error
}

func (r *BusinessDataRuntime) Enabled() bool {
	return r != nil && r.Assembly.Enabled()
}

// Close cancels maintenance and joins it before releasing its pools.
func (r *BusinessDataRuntime) Close() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		r.wg.Wait()
		r.err = r.Assembly.Close()
	})
	return r.err
}

func provideBusinessDataRuntime(
	cfg *config.Config, keys interfaces.TenantAPIKeyService, users interfaces.UserService,
	usage interfaces.UsageAnalyticsService, cleaner interfaces.ResourceCleaner,
) (*BusinessDataRuntime, error) {
	if cfg != nil && cfg.PersonalMCP != nil && cfg.PersonalMCP.Enabled &&
		cfg.PersonalMCP.BusinessData != nil && cfg.PersonalMCP.BusinessData.Enabled {
		if os.Getenv("DB_DRIVER") != "postgres" {
			return nil, &businessdata.Error{Code: businessdata.CodeBusinessDataUnsupported}
		}
		if usage == nil {
			return nil, fmt.Errorf("business data usage unavailable")
		}
	}
	return buildBusinessDataRuntime(cfg, keys, users, businessUsageSink{usage}, cleaner, secutils.GetAESKey,
		businessdata.BuildRuntimeAssembly)
}

type businessRuntimeBuilder func(
	context.Context, businessdata.RuntimeAssemblyConfig,
) (*businessdata.RuntimeAssembly, error)

func buildBusinessDataRuntime(
	cfg *config.Config, keys interfaces.TenantAPIKeyService, users interfaces.UserService,
	sink businessdata.OutboxSink, cleaner interfaces.ResourceCleaner, key func() []byte, build businessRuntimeBuilder,
) (*BusinessDataRuntime, error) {
	r := &BusinessDataRuntime{}
	if cfg == nil || cfg.PersonalMCP == nil || !cfg.PersonalMCP.Enabled ||
		cfg.PersonalMCP.BusinessData == nil || !cfg.PersonalMCP.BusinessData.Enabled {
		return r, nil
	}
	if err := config.ValidateBusinessData(cfg.PersonalMCP); err != nil {
		return nil, err
	}
	if keys == nil || users == nil || sink == nil || cleaner == nil || build == nil {
		return nil, fmt.Errorf("business data dependencies unavailable")
	}
	c := cfg.PersonalMCP.BusinessData
	r.Identity = service.NewBusinessDataIdentityProvider(keys, users)
	ctx, cancel := context.WithCancel(context.Background())
	assembly, err := build(ctx, businessdata.RuntimeAssemblyConfig{
		Assembly: businessdata.AssemblyConfig{
			PersonalMCPEnabled: true, BusinessFamilyConfigured: true, IdentityAvailable: true,
			AllowedOrigins: append([]string(nil), c.AllowedOrigins...), AllowIsolated: c.AllowIsolated,
		},
		PGDSN: c.PGDSN, InstanceID: c.InstanceID, SourceID: c.SourceID,
		SystemKeyFunc: key, Identity: r.Identity,
	})
	if err != nil || assembly == nil || !assembly.Enabled() {
		cancel()
		_ = assembly.Close()
		return nil, fmt.Errorf("business data runtime unavailable")
	}
	r.Assembly, r.cancel = assembly, cancel
	cleaner.RegisterWithName("BusinessDataRuntime", r.Close)
	r.startMaintenance(ctx, time.Duration(c.OutboxIntervalSeconds)*time.Second, func(ctx context.Context) {
		_, err := assembly.Control.DeliverOutbox(ctx, c.OutboxBatchSize, sink)
		if err != nil && ctx.Err() == nil {
			logger.Warnf(ctx, "business data outbox maintenance unavailable")
		}
	})
	r.startMaintenance(ctx, time.Duration(c.CleanupIntervalSeconds)*time.Second, func(ctx context.Context) {
		if _, err := assembly.Control.CleanupQueryLogs(ctx, uuid.NewString(), c.RetainDays,
			c.CleanupBatchSize); err != nil && ctx.Err() == nil {
			logger.Warnf(ctx, "business data retention maintenance unavailable")
		}
	})
	return r, nil
}

func (r *BusinessDataRuntime) startMaintenance(ctx context.Context, interval time.Duration, work func(context.Context)) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				work(ctx)
			}
		}
	}()
}

// businessUsageSink reconstructs attribution solely from the committed outbox.
// Business calls must bypass the ordinary best-effort MCP recorder.
type businessUsageSink struct {
	usage interfaces.UsageAnalyticsService
}

func (s businessUsageSink) RecordBusinessUsage(ctx context.Context, p businessdata.OutboxProjection) error {
	if s.usage == nil || p.PrincipalType != "user" || p.PrincipalID == "" || p.APIKeyID <= 0 ||
		(p.CallerTenantID != nil && *p.CallerTenantID <= 0) ||
		(p.EntryPoint != "external" && p.EntryPoint != "isolated") ||
		!businessdata.IsBusinessToolName(p.ToolName) {
		return fmt.Errorf("business data usage unavailable")
	}
	caller := types.Caller{UserID: p.PrincipalID}
	if p.CallerTenantID != nil {
		caller.TenantID = uint64(*p.CallerTenantID)
	}
	ctx = types.WithCaller(ctx, caller)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: p.PrincipalID})
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: uint64(p.APIKeyID)})
	return s.usage.RecordInboundMCP(ctx, types.MCPUsageReport{
		EventKey: p.EventKey, ToolName: p.ToolName, EntryPoint: "go_personal", Transport: "streamable_http",
		ClientName: p.ClientName, ClientVersion: p.ClientVersion, ClientSource: p.ClientSource,
		TraceID: p.TraceID, Success: p.Success, ErrorCode: p.ErrorCode, LatencyMs: p.LatencyMs, OccurredAt: p.OccurredAt,
	})
}
