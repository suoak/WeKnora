package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func readManifestMetadataRows(
	tx *gorm.DB,
	req types.PortalManifestRequest,
	ids []string,
) ([]types.PortalManifestDocumentMetadata, error) {
	if len(ids) == 0 || len(ids) > access.MaxDocumentAllowSet {
		return nil, access.ErrForbidden
	}
	var rows []types.PortalManifestDocumentMetadata
	err := tx.Raw(`SELECT k.id,k.tenant_id,k.knowledge_base_id,k.title,k.file_name,k.file_type,k.type,
   k.parse_status,k.enable_status,k.created_at,k.updated_at,k.file_hash,
   k.custom_metadata
 FROM knowledges k WHERE k.tenant_id=? AND k.knowledge_base_id=? AND k.id IN ? AND
   k.deleted_at IS NULL AND `+manifestReadable,
		req.TenantID, req.KBID, ids).
		Scan(&rows).
		Error
	return rows, err
}

// ReadPortalManifestContent checks live access before loading the requested content.
func (r *PortalPublishedManifestRepository) ReadPortalManifestContent(
	ctx context.Context,
	req types.PortalManifestRequest,
	q types.PortalManifestContentQuery,
) (*types.PortalManifestContentPageResult, error) {
	if !q.Valid() {
		return nil, access.ErrForbidden
	}
	out := &types.PortalManifestContentPageResult{Chunks: []*types.Chunk{}}
	checked, err := r.readAndConsume(
		ctx,
		req,
		[]string{q.DocumentID},
		func(tx *gorm.DB, _ *types.PortalKBManifest) error {
			metadata, err := readManifestMetadataRows(tx, req, []string{q.DocumentID})
			if err != nil {
				return err
			}
			if len(metadata) != 1 || metadata[0].ID != q.DocumentID {
				return access.ErrForbidden
			}
			out.Document = &metadata[0]
			if q.Kind == types.PortalManifestContentMetadata {
				return nil
			}
			if q.Kind == types.PortalManifestContentAll {
				// Preserve the original complete-read bound, which counts disabled
				// and non-text rows too. Enabled non-text rows remain a neutral deny.
				var rawCount, nonText int64
				if err := tx.Raw(`SELECT count(*),count(*) FILTER (WHERE is_enabled=true AND chunk_type IS DISTINCT
   FROM 'text') FROM chunks WHERE tenant_id=? AND knowledge_base_id=? AND
   knowledge_id=? AND deleted_at IS NULL`,
					req.TenantID, req.KBID, q.DocumentID,
				).Row().Scan(&rawCount, &nonText); err != nil {
					return err
				}
				if rawCount > 1000 || nonText > 0 {
					return access.ErrForbidden
				}
			}
			where := `c.tenant_id=? AND c.knowledge_base_id=? AND c.knowledge_id=? AND c.deleted_at IS
   NULL AND c.is_enabled=true AND c.chunk_type='text'`
			args := []any{req.TenantID, req.KBID, q.DocumentID}
			if q.Kind == types.PortalManifestContentChunk {
				where += " AND c.id=?"
				args = append(args, q.ChunkID)
			}
			if q.Kind == types.PortalManifestContentMatches {
				where += ` AND c.id IN (WITH eligible AS (
 SELECT id,ROW_NUMBER() OVER (ORDER BY chunk_index,id) AS ordinal,
   STRPOS(LOWER(content),LOWER(?))>0 AS matched
 FROM chunks WHERE tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND
   deleted_at IS NULL AND is_enabled=true AND chunk_type='text'
 ) SELECT id FROM eligible WHERE ordinal IN (SELECT ordinal FROM eligible WHERE
   matched UNION SELECT ordinal-1 FROM eligible WHERE matched UNION SELECT ordinal+1
   FROM eligible WHERE matched))`
				args = append(args, q.Query, req.TenantID, req.KBID, q.DocumentID)
			}
			if err := tx.Raw("SELECT count(*) FROM chunks c WHERE "+where, args...).Scan(&out.Total).Error; err != nil {
				return err
			}
			if q.Kind == types.PortalManifestContentAll && out.Total > 1000 {
				return access.ErrForbidden
			}
			if int64(q.Offset) >= out.Total {
				return nil
			}
			vars := append(append([]any{}, args...), q.Offset, q.Limit)
			return tx.Raw(`SELECT c.id,c.tenant_id,c.knowledge_base_id,c.knowledge_id,c.content,c.chunk_index,
   c.chunk_type,c.is_enabled,c.parent_chunk_id,c.start_at,c.end_at,c.context_header,
   c.source_locators
 FROM chunks c WHERE `+where+` ORDER BY c.chunk_index,c.id OFFSET ? LIMIT ?`, vars...).
				Scan(&out.Chunks).
				Error
		},
	)
	if err != nil {
		return nil, err
	}
	out.Manifest = checked.Manifest
	return out, nil
}
