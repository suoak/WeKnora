//go:build portal_document_index_probe

package repository

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDocumentIndexProbeNeighborsUseEnabledTextStableOrderAndBytes(t *testing.T) {
	db := setupChunkTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE knowledges(id text,knowledge_base_id text)").Error)
	require.NoError(t, db.Exec("INSERT INTO knowledges VALUES('doc','kb')").Error)
	for _, spec := range []struct {
		id, kind, status string
		enabled          bool
	}{
		{"a-before", "text", "failed", true},
		{"b-disabled", "text", "ready", false},
		{"c-image", "image", "ready", true},
		{"m-anchor", "text", "ready", true},
		{"z-after", "text", "processing", true},
	} {
		row := makeChunk("kb", "doc", spec.kind)
		row.ID, row.ChunkIndex, row.Content, row.SourceContent = spec.id, 9, "body", strings.Repeat(
			"unselected immutable payload",
			10000,
		)
		row.IndexStatus = spec.status
		require.NoError(t, db.Create(row).Error)
		require.NoError(t, db.Model(row).Update("is_enabled", spec.enabled).Error)
	}
	repo := NewChunkRepository(db).(*chunkRepository)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	rows, err := repo.ReadDocumentIndexProbeRows(ctx, 1, "doc", "kb", "m-anchor", true, 12)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, []string{"a-before", "m-anchor", "z-after"}, []string{rows[0].ID, rows[1].ID, rows[2].ID})
	for _, row := range rows {
		require.Empty(t, row.SourceContent, "large unrelated fields are not selected")
	}
	rows, err = repo.ReadDocumentIndexProbeRows(ctx, 1, "doc", "kb", "m-anchor", true, 11)
	require.Error(t, err)
	require.Nil(t, rows, "neighbors cannot be skipped to fit budget")
	rows, err = repo.ReadDocumentIndexProbeRows(ctx, 2, "doc", "kb", "m-anchor", true, 12)
	require.Error(t, err)
	require.Nil(t, rows)
	rows, err = repo.ReadDocumentIndexProbeRows(ctx, 1, "other", "kb", "m-anchor", true, 12)
	require.Error(t, err)
	require.Nil(t, rows)
}

func TestDocumentIndexProbeGrowthAndLiveSourceProofDeny(t *testing.T) {
	for _, mode := range []string{"growth", "source_revoke", "published_source_revoke"} {
		t.Run(mode, func(t *testing.T) {
			db := setupChunkTestDB(t)
			require.NoError(t, db.Exec("CREATE TABLE knowledges(id text,knowledge_base_id text)").Error)
			require.NoError(t, db.Exec("INSERT INTO knowledges VALUES('doc','kb')").Error)
			row := makeChunk("kb", "doc", types.ChunkTypeText)
			row.ID, row.Content = "anchor", "body"
			require.NoError(t, db.Create(row).Error)
			repo := NewChunkRepository(db).(*chunkRepository)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			revoked := false
			ctx, err := types.WithExactDocumentScope(
				ctx,
				types.ExactDocumentScope{
					TenantID: 1, KnowledgeID: "doc", KBID: "kb",
					Read: func(context.Context) error {
						if revoked {
							return types.ErrExactDocumentScope
						}
						return nil
					}, Commit: func(*gorm.DB) error { return nil },
				},
			)
			require.NoError(t, err)
			if mode == "published_source_revoke" {
				ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "synthetic-owner"})
				ctx, err = types.WithExactPublishedDocumentRead(ctx, 17, types.ExactDocumentScope{
					TenantID: 1, KnowledgeID: "doc", KBID: "kb", Read: func(context.Context) error {
						if revoked {
							return types.ErrExactDocumentScope
						}
						return nil
					},
				})
				require.NoError(t, err)
			}
			mutated := false
			if mode == "growth" {
				require.NoError(
					t,
					db.Callback().Query().Before("gorm:query").Register("probe_growth", func(tx *gorm.DB) {
						if !mutated && tx.Statement.Schema != nil && tx.Statement.Schema.Name == "Chunk" {
							mutated = true
							require.NoError(
								t,
								db.Exec(
									"UPDATE chunks SET content='body grew beyond metadata' WHERE id='anchor'",
								).Error,
							)
						}
					}),
				)
			} else {
				revokeAfterRead := func(tx *gorm.DB) {
					if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "Chunk" {
						revoked = true
					}
				}
				require.NoError(t, db.Callback().Query().After("gorm:after_query").Register("probe_source_revoke", revokeAfterRead))
			}
			rows, err := repo.ReadDocumentIndexProbeRows(ctx, 1, "doc", "kb", "anchor", false, 4)
			require.Error(t, err)
			require.Nil(t, rows)
		})
	}
}
