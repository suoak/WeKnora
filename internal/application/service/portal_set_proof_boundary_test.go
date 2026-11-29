package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPortalSetProofRejectsChangesBeforeFirstConsumer(t *testing.T) {
	for _, mutation := range []string{"key-revoked", "membership", "source-version", "private-owner"} {
		t.Run(mutation, func(t *testing.T) {
			f := fixture.New(t)
			f.PreparePublished(t)
			require.NoError(t, f.DB.Exec(
				`CREATE TABLE IF NOT EXISTS feishu_private_kbs(kb_id TEXT PRIMARY KEY,owner_id TEXT)`,
			).Error)
			f.DB = types.EnablePrivateKBGuards(f.DB)
			s := publishedServiceM7(t, f)
			var c types.Chunk
			require.NoError(t, f.DB.Where("knowledge_id=? AND chunk_type=?",
				"public-doc", types.ChunkTypeText).First(&c).Error)
			var once sync.Once
			s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
				return portalV1Driver{f: func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
					once.Do(func() {
						q := ""
						switch mutation {
						case "key-revoked":
							q = `UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`
						case "membership":
							q = `UPDATE tenant_members SET status='suspended' WHERE user_id='A' AND tenant_id=1`
						case "source-version":
							q = `UPDATE chunks SET content='NEW_SOURCE_VERSION' WHERE knowledge_id='public-doc'`
						case "private-owner":
							q = `INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES ('public-kb','B')`
						}
						require.NoError(t, f.DB.Exec(q).Error)
					})
					return []*types.RetrieveResult{{Results: []*types.IndexWithScore{{
						KnowledgeID: c.KnowledgeID, KnowledgeBaseID: c.KnowledgeBaseID,
						ChunkID: c.ID, Content: c.Content, SourceType: types.ChunkSourceType,
					}}}}, nil
				}}, nil
			}
			consumed := 0
			s.Consumers = []func(context.Context, []PortalMCPHit) error{
				func(context.Context, []PortalMCPHit) error { consumed++; return nil },
			}
			ctx := context.WithValue(fixture.Key("A", 1, 1, true), types.UserIDContextKey, "A")
			ctx = access.WithPortalSetProof(ctx)
			result, err := s.Search(ctx, []string{"public-kb"}, "query", "keyword", 10)
			require.Error(t, err)
			require.Nil(t, result)
			require.Zero(t, consumed, "candidate-phase facts cannot authorize the first external consumer")
		})
	}
}

func TestPortalSetProofCandidateBaseFactsReduceRepeatedKBReads(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	s := publishedServiceM7(t, f)
	var c types.Chunk
	require.NoError(t, f.DB.Where("knowledge_id=? AND chunk_type=?",
		"public-doc", types.ChunkTypeText).First(&c).Error)
	s.SearchCapabilities = func(context.Context, access.PortalKBDescriptor) ([]string, error) {
		return []string{"keyword", "semantic"}, nil
	}
	s.Embed = func(context.Context, access.PortalKBDescriptor, string) ([]float32, error) {
		return []float32{1}, nil
	}
	s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		return portalV1Driver{f: func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
			return []*types.RetrieveResult{{Results: []*types.IndexWithScore{{
				KnowledgeID: c.KnowledgeID, KnowledgeBaseID: c.KnowledgeBaseID,
				ChunkID: c.ID, Content: c.Content, SourceType: types.ChunkSourceType,
			}}}}, nil
		}}, nil
	}
	var kbReads atomic.Int64
	require.NoError(t, f.DB.Callback().Query().Before("gorm:query").Register("proof-base-kb-count",
		func(db *gorm.DB) {
			if db.Statement.Table == "knowledge_bases" && db.Statement.Schema != nil &&
				db.Statement.Schema.Name == "KnowledgeBase" {
				kbReads.Add(1)
			}
		}))
	ctx := context.WithValue(fixture.Key("A", 1, 1, true), types.UserIDContextKey, "A")
	control, err := s.Search(ctx, []string{"public-kb"}, "query", "hybrid", 10)
	require.NoError(t, err)
	controlReads := kbReads.Swap(0)
	candidate, err := s.Search(access.WithPortalSetProof(ctx), []string{"public-kb"}, "query", "hybrid", 10)
	require.NoError(t, err)
	candidateReads := kbReads.Load()
	require.Equal(t, control, candidate, "fact indexing cannot change candidates, ranking or completeness")
	require.Positive(t, candidateReads)
	require.Less(t, candidateReads, controlReads)
	t.Logf("synthetic actual coordinator KB metadata reads: control=%d indexed=%d", controlReads, candidateReads)
}

func TestPortalSetProofRevalidatesBetweenConsumersAndBeforeReturn(t *testing.T) {
	for _, boundary := range []string{"between-consumers", "after-last-consumer"} {
		mutations := []string{
			"unchanged", "key-revoked", "source-version", "publication", "private-owner",
			"membership", "tenant-scope-removed", "private-owner-transfer",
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
				s := publishedServiceM7(t, f)
				var c types.Chunk
				require.NoError(
					t,
					f.DB.Where("knowledge_id=? AND chunk_type=?", "public-doc", types.ChunkTypeText).First(&c).Error,
				)
				if mutation == "private-owner-transfer" {
					require.NoError(t, f.DB.Exec(
						`INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES ('public-kb','A')`,
					).Error)
				}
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
						case "tenant-scope-removed":
							q = `UPDATE tenant_api_keys SET personal_scope_mode='fixed' WHERE id=1;
							 DELETE FROM api_key_kb_scopes WHERE api_key_id=1;
							 DELETE FROM api_key_tenant_scopes WHERE api_key_id=1`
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
				ctx := context.WithValue(fixture.Key("A", 1, 1, true), types.UserIDContextKey, "A")
				ctx = access.WithPortalSetProof(ctx)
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
