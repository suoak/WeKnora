package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// SQL parse/shape tests attest neither PG execution nor MVCC equivalence.
func TestPortalManifestOrdinaryPolicyPrecedesOnlyTopK(t *testing.T) {
	for _, kind := range []types.RetrieverType{types.KeywordsRetrieverType, types.VectorRetrieverType} {
		t.Run(string(kind), func(t *testing.T) {
			p := types.RetrieveParams{
				Query:         "ordinary",
				Embedding:     []float32{1, 0, 0},
				TopK:          20,
				Threshold:     -1,
				RetrieverType: kind,
				KnowledgeIDs:  []string{"allowed", "second"},
			}
			query, args := manifestRetrievalSQL(nil, 99, "kb", p)
			require.Equal(t, 1, strings.Count(strings.ToUpper(query), " LIMIT "))
			limit := strings.LastIndex(query, " LIMIT ")
			require.Positive(t, limit)
			for _, proof := range []string{
				"epoch.generation<=0",
				"epoch.incarnation IS NULL",
				"inventory.tenant_id<>acl_b.tenant_id",
				"knowledge_access_policies deny",
				"deny.content_class='mixed'",
				"acl_k.channel IS DISTINCT FROM 'feishu_personal'",
				"personal_exact_receipt_v1",
				"feishu_private_kbs",
				"evaluation_runs",
				"legacy_access_state IS DISTINCT FROM 'unmanaged'",
				"acl_k.id IN (",
				"acl_c.id=embeddings.source_id",
			} {
				index := strings.Index(query, proof)
				require.GreaterOrEqual(t, index, 0, proof)
				require.Less(t, index, limit, proof)
			}
			require.Equal(t, []any{"allowed", "second"}, args[len(args)-2:])
			require.NotContains(t, query, "'allowed'")
		})
	}
}

func TestPortalManifestNativeDriverHasNoNilGrantFallback(t *testing.T) {
	var driver *pgRepository
	_, err := driver.RetrievePortalManifest(context.Background(), nil, types.RetrieveParams{})
	require.Error(t, err)
}
