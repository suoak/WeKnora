package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type manifestBodyConsumerStore struct {
	*manifestConsumerStore
	afterBody func()
	foreign   bool
}

func (s *manifestBodyConsumerStore) ReadPortalManifestContent(
	_ context.Context,
	_ types.PortalManifestRequest,
	q types.PortalManifestContentQuery,
) (*types.PortalManifestContentPageResult, error) {
	m := s.m
	doc := s.row
	p := &types.PortalManifestContentPageResult{
		Manifest: &m,
		Document: &doc,
		Total:    1,
		Chunks: []*types.Chunk{
			{
				ID:              "manifest-chunk",
				KnowledgeID:     doc.ID,
				KnowledgeBaseID: doc.KnowledgeBaseID,
				TenantID:        doc.TenantID,
				Content:         "ordinary content",
				IsEnabled:       true,
				ChunkType:       types.ChunkTypeText,
				ChunkIndex:      1,
			},
		},
	}
	if q.Kind == types.PortalManifestContentMetadata {
		p.Total = 0
		p.Chunks = nil
	} else if q.Offset > 0 {
		p.Chunks = nil
	}
	if s.foreign && len(p.Chunks) > 0 {
		p.Chunks[0].TenantID = 100
	}
	if s.afterBody != nil {
		s.afterBody()
	}
	return p, nil
}

type manifestBodyConsumerEngine struct {
	store  *manifestConsumerStore
	legacy bool
	after  func()
}

func (s *manifestBodyConsumerEngine) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (s *manifestBodyConsumerEngine) Retrieve(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
	s.legacy = true
	return nil, access.ErrForbidden
}

func (s *manifestBodyConsumerEngine) RetrievePortalManifest(
	_ context.Context,
	_ *access.PortalManifestGrant,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	if s.after != nil {
		s.after()
	}
	return []*types.RetrieveResult{
		{
			RetrieverEngineType: types.PostgresRetrieverEngineType,
			RetrieverType:       p.RetrieverType,
			Results: []*types.IndexWithScore{
				{
					ID:              "1",
					KnowledgeID:     s.store.row.ID,
					KnowledgeBaseID: s.store.row.KnowledgeBaseID,
					ChunkID:         "manifest-chunk",
					SourceID:        "manifest-chunk",
					SourceType:      types.ChunkSourceType,
					Content:         "ordinary content",
					Score:           1,
				},
			},
		},
	}, nil
}

func manifestBodyConsumerFixture(
	t *testing.T,
) (context.Context, *PortalMCPKnowledge, *manifestBodyConsumerStore, *manifestBodyConsumerEngine) {
	ctx, s, store, _ := newManifestConsumerService(t)
	body := &manifestBodyConsumerStore{manifestConsumerStore: store}
	s.Resolver.Manifest.Store = body
	engine := &manifestBodyConsumerEngine{store: store}
	s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) { return engine, nil }
	s.SearchCapabilities = func(context.Context, access.PortalKBDescriptor) ([]string, error) {
		return []string{"keyword"}, nil
	}
	return ctx, s, body, engine
}

func TestPortalManifestBodyConsumersAndFinalRevocation(t *testing.T) {
	for _, operation := range []string{"read", "page", "matches", "search", "grep"} {
		for _, scenario := range []string{"valid", "foreign_chunk", "revoked"} {
			t.Run(operation+"/"+scenario, func(t *testing.T) {
				ctx, s, store, engine := manifestBodyConsumerFixture(t)
				if scenario == "foreign_chunk" {
					store.foreign = true
				}
				if scenario == "revoked" {
					store.afterBody = func() { store.m.MissingOrInvalidEpochCount = 1 }
				}
				var hits []PortalMCPHit
				var err error
				switch operation {
				case "read":
					hits, err = s.ReadDocument(ctx, "manifest-doc")
				case "page":
					hits, _, err = s.ReadDocumentPage(ctx, "manifest-doc", 0, 20)
				case "matches":
					hits, _, err = s.ReadDocumentMatches(ctx, "manifest-doc", "ordinary", 0, 20)
				default:
					mode := "keyword"
					if operation == "grep" {
						mode = "grep"
					}
					var result *PortalMCPSearchResult
					result, err = s.Search(ctx, []string{"manifest-kb"}, "ordinary", mode, 20)
					if result != nil {
						hits = result.Results
					}
				}
				if scenario == "valid" {
					require.NoError(t, err)
					require.Len(t, hits, 1)
					require.Equal(t, "ordinary content", hits[0].Text)
				} else {
					require.Error(t, err)
					require.Empty(t, hits)
				}
				require.False(t, engine.legacy)
			})
		}
	}
}

func TestPortalManifestEachBodyConsumerAndFinalBoundaryIsFresh(t *testing.T) {
	ctx, s, store, _ := manifestBodyConsumerFixture(t)
	called := 0
	s.Consumers = []func(context.Context, []PortalMCPHit) error{
		func(context.Context, []PortalMCPHit) error { called++; store.m.BlockedDocumentCount = 1; return nil },
		func(context.Context, []PortalMCPHit) error { called++; return nil },
	}
	result, err := s.Search(ctx, []string{"manifest-kb"}, "ordinary", "keyword", 20)
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, 1, called)
	ctx, s, store, _ = manifestBodyConsumerFixture(t)
	s.Consumers = []func(context.Context, []PortalMCPHit) error{
		func(context.Context, []PortalMCPHit) error { store.m.BlockedDocumentCount = 1; return nil },
	}
	result, err = s.Search(ctx, []string{"manifest-kb"}, "ordinary", "keyword", 20)
	require.Error(t, err)
	require.Nil(t, result)
}
