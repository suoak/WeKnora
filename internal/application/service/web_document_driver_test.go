package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type forgedWebPGRepository struct {
	interfaces.RetrieveEngineRepository
	called bool
}

func (f *forgedWebPGRepository) Retrieve(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
	f.called = true
	return nil, nil
}

func TestWebDocumentHybridRequiresActualNativeDriverSeal(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	require.NoError(t, f.DB.Exec(
		"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error)
	ctx := fixture.Web("A", 1)
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
	require.NoError(t, err)
	member := targets[0].grant
	read, err := member.ParsedDocumentContext(ctx, "public-doc")
	require.NoError(t, err)
	params := types.RetrieveParams{
		Query: "needle", KnowledgeBaseIDs: []string{"public-kb"},
		KnowledgeIDs: []string{"public-doc"}, TopK: 1, RetrieverType: types.KeywordsRetrieverType,
	}
	forged := &forgedWebPGRepository{}
	engine := retriever.NewKVHybridRetrieveEngine(forged, types.PostgresRetrieverEngineType)
	_, err = engine.Retrieve(read, params)
	require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
	require.False(t, forged.called, "an enum-only repository cannot receive body retrieval")
	preminted, err := access.BindWebTextCanonicalProfile(read, f.Store.WebTextReadNamespace())
	require.NoError(t, err)
	_, err = engine.Retrieve(preminted, params)
	require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
	require.False(t, forged.called, "a higher-layer expected-store profile cannot replace a native driver")
	realDriver := pgdriver.NewPostgresRetrieveEngineRepository(f.DB)
	engine = retriever.NewKVHybridRetrieveEngine(realDriver, types.PostgresRetrieverEngineType)
	_, err = engine.Retrieve(read, params)
	require.ErrorIs(t, err, access.ErrDocumentFilterDenied, "SQLite cannot masquerade as the native PG boundary")
	_, err = access.WebTextCanonicalProfileFromContext(read)
	require.ErrorIs(t, err, access.ErrDocumentFilterDenied, "higher service did not mint a profile")
}

func TestWebDocumentFilenameFallbackDoesNotReadBodiesAfterRankFailure(t *testing.T) {
	_, a, _ := newWebClockFixture(t)
	ctx := fixture.Web("A", 1)
	targets, _, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "current_kb", KBID: "public-kb"})
	require.NoError(t, err)
	require.NotEmpty(t, targets)
	// A failed metadata/index channel must not switch to arbitrary per-file
	// body queries. There is deliberately no body repository or engine here.
	a.chunks, a.registry = nil, nil
	hits, _, err := a.searchDocuments(ctx, targets[0].grant, fixture.PublicText, []string{"public-doc"}, true)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, "filename", hits[0].Match)
	require.Empty(t, hits[0].Snippet)
	require.NoError(t, hits[0].validate(ctx))
}
