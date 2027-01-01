package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type manifestRetrieveFake struct {
	rows   []*types.IndexWithScore
	after  func()
	legacy bool
	got    types.RetrieveParams
}

func (s *manifestRetrieveFake) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (s *manifestRetrieveFake) Retrieve(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
	s.legacy = true
	return nil, ErrForbidden
}

func (s *manifestRetrieveFake) RetrievePortalManifest(
	_ context.Context,
	_ *PortalManifestGrant,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	s.got = p
	if s.after != nil {
		s.after()
	}
	return []*types.RetrieveResult{
		{Results: s.rows, RetrieverEngineType: types.PostgresRetrieverEngineType, RetrieverType: p.RetrieverType},
	}, nil
}

func TestPortalManifestRetrievalRequiresLiveIDsAndFreshFinal(t *testing.T) {
	for _, scenario := range []string{
		"valid",
		"mixed",
		"wrong_kb",
		"empty_doc",
		"unrequested_doc",
		"revoked",
		"missing_epoch",
		"off",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, r, store := manifestFixture(t)
			g, err := r.Authorize(ctx, 99, "kb")
			require.NoError(t, err)
			engine := &manifestRetrieveFake{
				rows: []*types.IndexWithScore{
					{
						KnowledgeID:     "doc",
						KnowledgeBaseID: "kb",
						ChunkID:         "chunk",
						SourceID:        "chunk",
						SourceType:      types.ChunkSourceType,
					},
				},
			}
			p := types.RetrieveParams{Query: "ordinary", TopK: 20, RetrieverType: types.KeywordsRetrieverType}
			switch scenario {
			case "mixed":
				p.KnowledgeIDs = []string{"doc", "foreign"}
				store.matched = []string{"doc"}
			case "wrong_kb":
				engine.rows[0].KnowledgeBaseID = "other"
			case "empty_doc":
				engine.rows[0].KnowledgeID = ""
			case "unrequested_doc":
				p.KnowledgeIDs = []string{"selected"}
			case "revoked":
				engine.after = func() { store.m.BlockedDocumentCount = 1 }
			case "missing_epoch":
				engine.after = func() { store.m.MissingOrInvalidEpochCount = 1 }
			case "off":
				r.Enabled = false
			}
			rows, err := g.Retrieve(ctx, engine, p)
			if scenario == "valid" {
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, []string{"kb"}, engine.got.KnowledgeBaseIDs)
				require.Empty(t, engine.got.KnowledgeIDs)
				require.Positive(t, store.checks)
			} else {
				require.Error(t, err)
				require.Nil(t, rows)
			}
			require.False(t, engine.legacy)
		})
	}
	var g *PortalManifestGrant
	require.False(t, g.AuthorizesSQLPool(nil))
}
