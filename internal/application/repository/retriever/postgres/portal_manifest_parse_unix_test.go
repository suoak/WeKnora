//go:build !windows

package postgres

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	pgquery "github.com/pganalyze/pg_query_go/v6"
	"github.com/stretchr/testify/require"
)

// The native parser faults in this worker's Windows CGO environment. This is a
// separate mandatory Linux check, not a skipped or passed local parse gate.
func TestPortalManifestOrdinarySQLParses(t *testing.T) {
	for _, kind := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
		t.Run(string(kind), func(t *testing.T) {
			q, _ := manifestRetrievalSQL(nil, 99, "kb", types.RetrieveParams{
				Query: "ordinary", Embedding: []float32{1, 0, 0},
				TopK: 20, Threshold: -1,
				RetrieverType: kind, KnowledgeIDs: []string{"doc"},
			})
			_, err := pgquery.Parse(q)
			require.NoError(t, err)
		})
	}
}
