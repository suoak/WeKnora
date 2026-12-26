package mcpserver

import (
	"context"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/mark3labs/mcp-go/server"
)

type personalBusinessFamily interface {
	Enabled() bool
	VisibleTools(context.Context, businessdata.PersonalIdentityProvider, string,
		businessdata.EntryPoint, []string) ([]businessdata.ToolName, error)
	Call(context.Context, businessdata.PersonalIdentityProvider,
		businessdata.ServiceCallInput) (*businessdata.ServiceCallResult, error)
	RecordDelivery(context.Context, string, bool) error
}

type personalBusinessAdapter struct{ service *businessdata.Service }

func (a personalBusinessAdapter) Enabled() bool { return a.service.Enabled() }
func (a personalBusinessAdapter) RecordDelivery(ctx context.Context, queryID string, accepted bool) error {
	return a.service.RecordDelivery(ctx, queryID, accepted)
}

func (a personalBusinessAdapter) VisibleTools(ctx context.Context, provider businessdata.PersonalIdentityProvider,
	bearer string, entry businessdata.EntryPoint, origins []string,
) ([]businessdata.ToolName, error) {
	return a.service.WithIdentityProvider(provider).VisibleTools(ctx, bearer, entry, origins)
}

func (a personalBusinessAdapter) Call(ctx context.Context, provider businessdata.PersonalIdentityProvider,
	in businessdata.ServiceCallInput,
) (*businessdata.ServiceCallResult, error) {
	return a.service.WithIdentityProvider(provider).Call(ctx, in)
}

// ConfigurePersonalFamilies supplies optional business wiring without changing
// the knowledge family's original scope/retrieve/Portal authorization path.
func ConfigurePersonalFamilies(s *PersonalServer, cfg *config.Config,
	business *businessdata.Service, identityAvailable bool,
) *PersonalServer {
	if s == nil {
		s = NewDisabledPersonalServer()
	}
	s.business, s.businessOrigins, s.sharedProtocol = nil, nil, nil
	if cfg == nil || cfg.PersonalMCP == nil || !cfg.PersonalMCP.Enabled || !identityAvailable {
		s.enabled, s.sharedRoutes = false, false
		return s
	}
	s.sharedRoutes = true
	if business != nil && business.Enabled() {
		s.business = personalBusinessAdapter{service: business}
		if cfg.PersonalMCP.BusinessData != nil {
			s.businessOrigins = append([]string(nil), cfg.PersonalMCP.BusinessData.AllowedOrigins...)
		}
	}
	protocol := server.NewMCPServer("knowhub-personal", "0.3.0",
		server.WithToolCapabilities(false), server.WithRecovery())
	s.sharedProtocol = server.NewStreamableHTTPServer(protocol, server.WithStateLess(true))
	return s
}
