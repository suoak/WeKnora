//go:build portal_document_index_probe

package repository

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

var errDocumentIndexProbeRead = errors.New("document index probe canonical read denied")

type documentIndexProbeHeader struct {
	ID           string
	ChunkIndex   int
	ContentBytes int
}

// ReadDocumentIndexProbeRows is a tag-only, single-document canonical reader.
// neighbors selects immediate enabled-text neighbors, including failed/processing
// index statuses. Metadata is bounded before any content is fetched. Missing or
// enlarged rows deny; there is no skip/truncate fallback that could fake adjacency.
func (r *chunkRepository) ReadDocumentIndexProbeRows(
	ctx context.Context, tenant uint64, doc, kb, anchor string, neighbors bool, byteLimit int,
) ([]*types.Chunk, error) {
	if tenant == 0 || doc == "" || kb == "" || anchor == "" || byteLimit < 1 || byteLimit > 8<<20 {
		return nil, errDocumentIndexProbeRead
	}
	byteLength := "octet_length(content)"
	if r.db.Name() == "sqlite" {
		byteLength = "length(CAST(content AS BLOB))"
	} else if r.db.Name() != "postgres" {
		return nil, errDocumentIndexProbeRead
	}
	var rows []*types.Chunk
	read := func(current context.Context) error {
		db := r.db.WithContext(current)
		check := func() error {
			if err := types.CheckPrivateKBRead(db, doc, kb); err != nil {
				return err
			}
			return types.CheckLegacySourceRead(db, doc, kb)
		}
		if err := check(); err != nil {
			return err
		}
		query := func() *gorm.DB {
			return db.Table("chunks").Where(
				"tenant_id=? AND knowledge_id=? AND knowledge_base_id=? AND deleted_at IS NULL AND is_enabled=? AND chunk_type=?",
				tenant, doc, kb, true, types.ChunkTypeText)
		}
		var center []documentIndexProbeHeader
		projection := "id,chunk_index," + byteLength + " AS content_bytes"
		if err := query().Select(projection).Where("id=?", anchor).Limit(1).Find(&center).Error; err != nil {
			return err
		}
		if len(center) != 1 {
			return errDocumentIndexProbeRead
		}
		headers := append([]documentIndexProbeHeader(nil), center...)
		if neighbors {
			for _, direction := range []struct{ op, order string }{
				{"<", "chunk_index DESC,id DESC"}, {">", "chunk_index ASC,id ASC"},
			} {
				var side []documentIndexProbeHeader
				predicate := "(chunk_index " + direction.op + " ? OR (chunk_index=? AND id " + direction.op + " ?))"
				if err := query().Select(projection).Where(predicate, center[0].ChunkIndex,
					center[0].ChunkIndex, anchor).Order(direction.order).Limit(1).Find(&side).Error; err != nil {
					return err
				}
				headers = append(headers, side...)
			}
		}
		remaining := byteLimit
		clauses := make([]string, 0, len(headers))
		args := make([]any, 0, len(headers)*2)
		for _, h := range headers {
			if h.ContentBytes < 0 || h.ContentBytes > 2<<20 || h.ContentBytes > remaining {
				return errDocumentIndexProbeRead
			}
			remaining -= h.ContentBytes
			clauses = append(clauses, "(id=? AND "+byteLength+"<=?)")
			args = append(args, h.ID, h.ContentBytes)
		}
		// A concurrent growth cannot exceed the previously budgeted body bytes.
		// Disappearance/type/enable/identity change makes the exact row set fail.
		if err := db.Model(&types.Chunk{}).
			Select("id,tenant_id,knowledge_id,knowledge_base_id,content,chunk_index,is_enabled,chunk_type,deleted_at").Where(
			"tenant_id=? AND knowledge_id=? AND knowledge_base_id=? AND is_enabled=? AND chunk_type=?",
			tenant, doc, kb, true, types.ChunkTypeText).Where("("+strings.Join(clauses, " OR ")+")", args...).
			Order("chunk_index ASC,id ASC").Limit(3).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) != len(headers) {
			return errDocumentIndexProbeRead
		}
		sort.Slice(headers, func(i, j int) bool {
			if headers[i].ChunkIndex != headers[j].ChunkIndex {
				return headers[i].ChunkIndex < headers[j].ChunkIndex
			}
			return headers[i].ID < headers[j].ID
		})
		for i, row := range rows {
			if row == nil || row.ID != headers[i].ID || row.ChunkIndex != headers[i].ChunkIndex ||
				row.TenantID != tenant || row.KnowledgeID != doc || row.KnowledgeBaseID != kb ||
				row.DeletedAt.Valid || !row.IsEnabled || row.ChunkType != types.ChunkTypeText ||
				len(row.Content) > headers[i].ContentBytes {
				return errDocumentIndexProbeRead
			}
		}
		return check()
	}
	var err error
	if _, t, d, k, exact := types.ExactPublishedDocumentIdentity(ctx); exact {
		if t != tenant || d != doc || k != kb {
			return nil, types.ErrExactDocumentScope
		}
		err = types.ReadExactPublishedPage(ctx, doc, read)
	} else if t, d, k, exact := types.ExactDocumentIdentity(ctx); exact {
		if t != tenant || d != doc || k != kb {
			return nil, types.ErrExactDocumentScope
		}
		err = types.ReadExactWorkerPage(ctx, tenant, doc, kb, read)
	} else {
		err = read(ctx)
	}
	if err != nil {
		return nil, err
	}
	return rows, nil
}
