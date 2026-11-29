package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestPortalSetProofRevalidatesBetweenConsumersAndBeforeReturn(t *testing.T) {
	for _, boundary := range []string{"between-consumers", "after-last-consumer"} {
		mutations := []string{
			"unchanged", "key-revoked", "source-version", "publication", "private-owner",
			"membership", "scope-mode", "private-owner-transfer",
		}
		for _, mutation := range mutations {
			t.Run(boundary+"/"+mutation, func(t *testing.T) {
				f := fixture.New(t)
				f.PreparePublished(t)
				require.NoError(
					t,
					f.DB.Exec(
						`CREATE TABLE IF NOT EXISTS feishu_private_kbs(kb_id TEXT PRIMARY KEY,owner_id TEXT)`,
					).Error,
				)
				f.DB = types.EnablePrivateKBGuards(f.DB)
				if mutation == "private-owner-transfer" {
					require.NoError(t, f.DB.Exec(
						`INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES ('public-kb','A')`,
					).Error)
				}
				s := publishedServiceM7(t, f)
				var c types.Chunk
				require.NoError(
					t,
					f.DB.Where("knowledge_id=? AND chunk_type=?", "public-doc", types.ChunkTypeText).First(&c).Error,
				)
				s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
					return portalV1Driver{
						f: func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
							return []*types.RetrieveResult{
								{
									Results: []*types.IndexWithScore{
										{
											KnowledgeID:     c.KnowledgeID,
											KnowledgeBaseID: c.KnowledgeBaseID,
											ChunkID:         c.ID,
											Content:         c.Content,
											SourceType:      types.ChunkSourceType,
										},
									},
								},
							}, nil
						},
					}, nil
				}
				consumed := 0
				s.Consumers = []func(context.Context, []PortalMCPHit) error{
					func(context.Context, []PortalMCPHit) error {
						consumed++
						q := ""
						switch mutation {
						case "key-revoked":
							q = `UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`
						case "source-version":
							q = `UPDATE chunks SET content='NEW_SOURCE_VERSION' WHERE knowledge_id='public-doc'`
						case "publication":
							q = `UPDATE tenant_portal_configs SET status='archived' WHERE tenant_id=99`
						case "private-owner":
							q = `INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES ('public-kb','B')`
						case "membership":
							q = `UPDATE tenant_members SET status='suspended' WHERE user_id='A' AND tenant_id=1`
						case "scope-mode":
							q = `UPDATE tenant_api_keys SET personal_scope_mode='invalid' WHERE id=1`
						case "private-owner-transfer":
							q = `UPDATE feishu_private_kbs SET owner_id='B' WHERE kb_id='public-kb'`
						}
						if q != "" {
							require.NoError(t, f.DB.Exec(q).Error)
						}
						return nil
					},
				}
				if boundary == "between-consumers" {
					s.Consumers = append(
						s.Consumers,
						func(context.Context, []PortalMCPHit) error { consumed++; return nil },
					)
				}
				ctx := access.WithPortalSetProof(fixture.Key("A", 1, 1, true))
				result, err := s.Search(ctx, []string{"public-kb"}, "query", "keyword", 10)
				if mutation == "unchanged" {
					require.NoError(t, err)
					require.Len(t, result.Results, 1)
					require.Equal(t, len(s.Consumers), consumed)
				} else {
					require.Error(t, err)
					require.Nil(t, result)
					require.Equal(t, 1, consumed,
						"no second model consumer or final output may use the preceding boundary's facts")
				}
			})
		}
	}
}
