package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/mcp"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// recordingMCPService pins how many times each list path is reached. It
// embeds the full interface and overrides only the methods registerMCPTools
// consults, so an unset mode that must not load services fails loudly if it
// reaches any of them. It also satisfies MCPMetadataService so explicit
// all/selected modes can finish directory registration without a live server.
type recordingMCPService struct {
	interfaces.MCPServiceService
	listAllCalls    int
	listAllTenant   uint64
	listByIDsCalls  int
	listByIDsTenant uint64
	listByIDs       []string
	services        []*types.MCPService
}

func (s *recordingMCPService) ListMCPServices(
	_ context.Context, tenantID uint64,
) ([]*types.MCPService, error) {
	s.listAllCalls++
	s.listAllTenant = tenantID
	return s.services, nil
}

func (s *recordingMCPService) ListMCPServicesByIDs(
	_ context.Context, tenantID uint64, ids []string,
) ([]*types.MCPService, error) {
	s.listByIDsCalls++
	s.listByIDsTenant = tenantID
	s.listByIDs = append([]string(nil), ids...)
	out := make([]*types.MCPService, 0, len(ids))
	for _, id := range ids {
		for _, svc := range s.services {
			if svc != nil && svc.ID == id {
				out = append(out, svc)
			}
		}
	}
	return out, nil
}

func (s *recordingMCPService) GetMCPMetadata(
	context.Context, uint64, string,
) (*types.MCPMetadata, error) {
	return nil, nil
}

func (s *recordingMCPService) ListMCPMetadataSummaries(
	context.Context, uint64, []*types.MCPService,
) (map[string]*types.MCPMetadataSummary, error) {
	return nil, nil
}

func (s *recordingMCPService) PersistMCPMetadata(
	context.Context, uint64, string, []*types.MCPTool, string,
) error {
	return nil
}

func (s *recordingMCPService) RefreshMCPMetadata(
	context.Context, uint64, string,
) (*types.MCPMetadata, error) {
	return nil, nil
}

func TestRegisterMCPToolsUnsetModeLoadsNoServices(t *testing.T) {
	ctx := types.WithExecutionTenant(context.Background(), 7)
	rec := &recordingMCPService{services: []*types.MCPService{
		{ID: "svc-a", Name: "Service A", TenantID: 7, Enabled: true},
	}}
	svc := &agentService{
		mcpServiceService: rec,
		mcpManager:        &mcp.MCPManager{},
	}
	registry := tools.NewToolRegistry()

	cfg := &types.AgentConfig{} // MCPSelectionMode left unset
	svc.registerMCPTools(ctx, registry, cfg)

	require.Zero(t, rec.listAllCalls,
		"an unset MCP mode must not enumerate every service in the tenant")
	require.Zero(t, rec.listByIDsCalls,
		"an unset MCP mode must not resolve a selected list")
	require.Empty(t, rec.listByIDs,
		"an unset MCP mode must not reach the selected-ID list path")
	require.Empty(t, cfg.MCPServices,
		"an unset MCP mode must freeze to no services, not to every service")
	require.NotEqual(t, "all", cfg.MCPSelectionMode,
		"an unset MCP mode must not resolve to the all-services scope")
	require.Empty(t, registry.ListTools(),
		"an unset MCP mode must register no MCP tools")
	require.False(t, registry.HasMCPServer("svc-a"),
		"an unset MCP mode must not authorize the tenant's services")
}

func TestRegisterMCPToolsNoneModeLoadsNoServices(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *types.AgentConfig
	}{
		{
			name: "explicit none",
			cfg:  &types.AgentConfig{MCPSelectionMode: "none"},
		},
		{
			name: "explicit none ignores stale selected ids",
			cfg: &types.AgentConfig{
				MCPSelectionMode: "none",
				MCPServices:      []string{"svc-a"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.WithExecutionTenant(context.Background(), 7)
			rec := &recordingMCPService{services: []*types.MCPService{
				{ID: "svc-a", Name: "Service A", TenantID: 7, Enabled: true},
			}}
			svc := &agentService{
				mcpServiceService: rec,
				mcpManager:        &mcp.MCPManager{},
			}
			registry := tools.NewToolRegistry()

			svc.registerMCPTools(ctx, registry, tc.cfg)

			require.Zero(t, rec.listAllCalls,
				"mode none must not enumerate every service in the tenant")
			require.Zero(t, rec.listByIDsCalls,
				"mode none must not resolve a selected list")
			require.Empty(t, registry.ListTools(),
				"mode none must register no MCP tools")
			require.False(t, registry.HasMCPServer("svc-a"),
				"mode none must not authorize the tenant's services")
			require.Equal(t, "none", tc.cfg.MCPSelectionMode)
		})
	}
}

func TestRegisterMCPToolsExplicitAllLoadsTenantServices(t *testing.T) {
	ctx := types.WithExecutionTenant(context.Background(), 7)
	rec := &recordingMCPService{services: []*types.MCPService{
		{ID: "svc-enabled", Name: "Enabled", TenantID: 7, Enabled: true},
		{ID: "svc-disabled", Name: "Disabled", TenantID: 7, Enabled: false},
		{ID: "svc-enabled-2", Name: "Enabled 2", TenantID: 7, Enabled: true},
	}}
	svc := &agentService{
		mcpServiceService: rec,
		mcpManager:        &mcp.MCPManager{},
	}
	registry := tools.NewToolRegistry()

	cfg := &types.AgentConfig{MCPSelectionMode: "all"}
	svc.registerMCPTools(ctx, registry, cfg)

	require.Equal(t, 1, rec.listAllCalls)
	require.Equal(t, uint64(7), rec.listAllTenant)
	require.Zero(t, rec.listByIDsCalls)
	require.ElementsMatch(t, []string{tools.ToolCallMCPTool, tools.ToolDiscoverMCPTools},
		registry.ListTools())
	require.True(t, registry.HasMCPServer("svc-enabled"))
	require.True(t, registry.HasMCPServer("svc-enabled-2"))
	require.False(t, registry.HasMCPServer("svc-disabled"),
		"a disabled service is not registered even in all mode")
	require.Equal(t, "all", cfg.MCPSelectionMode)
}

func TestRegisterMCPToolsSelectedModeLoadsOnlySelectedServices(t *testing.T) {
	ctx := types.WithExecutionTenant(context.Background(), 7)
	rec := &recordingMCPService{services: []*types.MCPService{
		{ID: "svc-not-selected", Name: "Not Selected", TenantID: 7, Enabled: true},
		{ID: "svc-selected", Name: "Selected", TenantID: 7, Enabled: true},
		{ID: "svc-selected-disabled", Name: "Selected Disabled", TenantID: 7, Enabled: false},
	}}
	svc := &agentService{
		mcpServiceService: rec,
		mcpManager:        &mcp.MCPManager{},
	}
	registry := tools.NewToolRegistry()

	cfg := &types.AgentConfig{
		MCPSelectionMode: "selected",
		MCPServices:      []string{"svc-selected", "svc-selected-disabled"},
	}
	svc.registerMCPTools(ctx, registry, cfg)

	require.Zero(t, rec.listAllCalls,
		"selected mode must not enumerate every service in the tenant")
	require.Equal(t, 1, rec.listByIDsCalls)
	require.Equal(t, uint64(7), rec.listByIDsTenant)
	require.Equal(t, []string{"svc-selected", "svc-selected-disabled"}, rec.listByIDs)
	require.ElementsMatch(t, []string{tools.ToolCallMCPTool, tools.ToolDiscoverMCPTools},
		registry.ListTools())
	require.True(t, registry.HasMCPServer("svc-selected"))
	require.False(t, registry.HasMCPServer("svc-not-selected"))
	require.False(t, registry.HasMCPServer("svc-selected-disabled"))
	require.Equal(t, "selected", cfg.MCPSelectionMode)
}

func TestRegisterMCPToolsSelectedModeWithoutOptionsLoadsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{name: "missing options"},
		{name: "empty options", ids: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := types.WithExecutionTenant(context.Background(), 7)
			rec := &recordingMCPService{services: []*types.MCPService{
				{ID: "svc-a", Name: "Service A", TenantID: 7, Enabled: true},
			}}
			svc := &agentService{
				mcpServiceService: rec,
				mcpManager:        &mcp.MCPManager{},
			}
			registry := tools.NewToolRegistry()

			cfg := &types.AgentConfig{MCPSelectionMode: "selected", MCPServices: tc.ids}
			svc.registerMCPTools(ctx, registry, cfg)

			require.Zero(t, rec.listAllCalls)
			require.Zero(t, rec.listByIDsCalls)
			require.Empty(t, registry.ListTools())
			require.False(t, registry.HasMCPServer("svc-a"))
			require.Equal(t, "selected", cfg.MCPSelectionMode)
		})
	}
}

func TestUnsetMCPModeRegistersNoServicesForOwnerAndSharedRuns(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "owner"
		if shared {
			name = "shared read-only"
		}
		t.Run(name, func(t *testing.T) {
			session := &sessionService{
				cfg:                   &config.Config{},
				webSearchProviderRepo: &sharedAgentWebSearchRepo{},
			}
			req := &types.QARequest{
				Session: &types.Session{ID: "session-1", TenantID: 7},
				CustomAgent: &types.CustomAgent{
					TenantID: 7,
					Config:   types.CustomAgentConfig{MaxIterations: 5},
				},
				SharedAgentReadOnly: shared,
			}
			agentConfig, err := session.buildAgentConfig(t.Context(), req, &types.Tenant{ID: 7}, 7)
			require.NoError(t, err)
			if shared {
				require.Equal(t, "none", agentConfig.MCPSelectionMode)
			} else {
				require.Empty(t, agentConfig.MCPSelectionMode,
					"the owner's own run keeps the unset default")
			}

			rec := &recordingMCPService{services: []*types.MCPService{
				{ID: "owner-svc", Name: "Owner Service", TenantID: 7, Enabled: true},
			}}
			svc := &agentService{
				mcpServiceService: rec,
				mcpManager:        &mcp.MCPManager{},
			}
			registry := tools.NewToolRegistry()
			svc.registerMCPTools(types.WithExecutionTenant(t.Context(), 7), registry, agentConfig)

			require.Zero(t, rec.listAllCalls)
			require.Zero(t, rec.listByIDsCalls)
			require.Empty(t, registry.ListTools())
			require.False(t, registry.HasMCPServer("owner-svc"))
		})
	}
}
