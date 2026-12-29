package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// webDocumentChunk is a row projection, not a new capability. A parsed Web page
// proves the one document before SQL and again before output. Calling Chunk's
// AfterFind once per row repeats the same source/lifecycle SQL for that document.
// Query filters and all exact-publication pre/post checks remain in force.
type webDocumentChunk types.Chunk

// ListWebDocumentTextPage is only available with an opaque parsed-Web binding.
// It does not serve raw files, workers, API keys or caller-supplied allowlists.
func (r *chunkRepository) ListWebDocumentTextPage(
	ctx context.Context, tenant uint64, document, kb string, limit int,
) ([]*types.Chunk, int64, error) {
	if tenant == 0 || document == "" || kb == "" || limit < 1 || limit > 100 {
		return nil, 0, access.ErrForbidden
	}
	check := func(current context.Context) error {
		if err := current.Err(); err != nil {
			return err
		}
		present, err := access.CheckWebPortalParsedDocument(current, tenant, kb, document)
		if err != nil {
			return err
		}
		if !present {
			return access.ErrForbidden
		}
		return types.CheckLegacySourceRead(r.db.WithContext(current), document, kb)
	}
	var projected []webDocumentChunk
	var total int64
	err := types.ReadExactPublishedPage(ctx, document, func(page context.Context) error {
		if err := check(page); err != nil {
			return err
		}
		query := r.db.WithContext(page).Model(&types.Chunk{}).
			Where("tenant_id=? AND knowledge_id=? AND knowledge_base_id=?", tenant, document, kb).
			Where("chunk_type=? AND is_enabled=? AND status IN ?", types.ChunkTypeText, true,
				[]int{int(types.ChunkStatusIndexed), int(types.ChunkStatusDefault)})
		if err := query.Count(&total).Error; err != nil {
			return err
		}
		// Scan a projection so the complete same-document proof runs once per
		// bounded page, rather than once for every Chunk AfterFind hook.
		if err := query.Order("chunk_index ASC, id ASC").Limit(limit).Scan(&projected).Error; err != nil {
			return err
		}
		for _, row := range projected {
			if row.TenantID != tenant || row.KnowledgeID != document || row.KnowledgeBaseID != kb ||
				row.ChunkType != types.ChunkTypeText || !row.IsEnabled || row.DeletedAt.Valid {
				return access.ErrForbidden
			}
		}
		return check(page)
	})
	if err != nil {
		return nil, 0, err
	}
	rows := make([]*types.Chunk, len(projected))
	for i := range projected {
		row := types.Chunk(projected[i])
		rows[i] = &row
	}
	return rows, total, nil
}
