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
	access.WebDocumentRanker
}

func (*pgRepository) webCanonicalRepository() {}

// NativeWebCanonicalRepository accepts the actual native driver type, rather
// than a wrapper that merely embeds its sealed interface or advertises PG.
func NativeWebCanonicalRepository(repository any) WebCanonicalRepository {
	driver, ok := repository.(*pgRepository)
	if !ok || driver == nil || driver.db == nil || driver.db.Name() != "postgres" {
		return nil
	}
	return driver
}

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

// A parsed Web publication query is one bounded read stage. The existing
// full verifier brackets SQL; native row/source hooks retain the same exact
// identity without reopening and hashing the file for each internal probe.
// Original unparsed MCP/private routes retain their original wrapper checks.
func (g *pgRepository) readWebParsedPublication(ctx context.Context, params types.RetrieveParams,
	read func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error),
) ([]*types.RetrieveResult, bool, error) {
	_, _, _, _, exact := types.ExactPublishedDocumentIdentity(ctx)
	if !access.WebPortalParsedReadPresent(ctx) || !exact && !types.FirstIndexedWebReadPresent(ctx) {
		return nil, false, nil
	}
	_, document, kb, scoped := types.ExactDocumentIdentity(ctx)
	if !scoped || len(params.KnowledgeBaseIDs) != 1 || params.KnowledgeBaseIDs[0] != kb ||
		len(params.KnowledgeIDs) != 1 || params.KnowledgeIDs[0] != document || params.TopK < 1 || params.TopK > 100 {
		return nil, true, types.ErrExactDocumentScope
	}
	var results []*types.RetrieveResult
	err := types.ReadExactPublishedPage(ctx, document, func(page context.Context) error {
		var err error
		results, err = read(page, params)
		return err
	})
	return results, true, err
}
