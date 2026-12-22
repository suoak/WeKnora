package postgres

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// WebCanonicalRepository is sealed to actual PostgreSQL repositories. Merely
// reporting a PostgreSQL EngineType cannot satisfy the native binding seam.
type WebCanonicalRepository interface {
	webCanonicalRepository()
	PrepareWebTextRetrieval(context.Context, types.RetrieveParams) (context.Context, types.RetrieveParams, error)
}

func (*pgRepository) webCanonicalRepository() {}

// PrepareWebTextRetrieval issues the native profile from this driver's actual
// connection namespace, then checks the unchanged document body contract.
func (g *pgRepository) PrepareWebTextRetrieval(ctx context.Context,
	params types.RetrieveParams,
) (context.Context, types.RetrieveParams, error) {
	if g == nil || g.db == nil || g.db.Name() != "postgres" {
		return nil, types.RetrieveParams{}, access.ErrDocumentFilterDenied
	}
	bound, err := access.BindWebTextCanonicalProfile(ctx, g.db.Config)
	if err != nil {
		return nil, types.RetrieveParams{}, err
	}
	params, err = access.GuardDocumentRetrieval(bound, types.PostgresRetrieverEngineType, params)
	return bound, params, err
}
