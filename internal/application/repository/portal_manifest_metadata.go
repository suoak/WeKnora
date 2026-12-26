package repository

import (
	"container/heap"
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

var _ types.PortalPublishedManifestMetadataStore = (*PortalPublishedManifestRepository)(nil)

type manifestMetadataCandidate struct {
	id, title, file string
	updated         time.Time
	rank            int
}

func manifestMetadataBefore(a, b manifestMetadataCandidate) bool {
	if a.rank != b.rank {
		return a.rank < b.rank
	}
	if !a.updated.Equal(b.updated) {
		return a.updated.After(b.updated)
	}
	// Within one fixed tenant/KB the full reference has the same prefix.
	return a.id < b.id
}

// Worst-first bounded heap: scans never retain N identities or metadata rows.
type manifestMetadataHeap []manifestMetadataCandidate

func (h manifestMetadataHeap) Len() int           { return len(h) }
func (h manifestMetadataHeap) Less(i, j int) bool { return manifestMetadataBefore(h[j], h[i]) }
func (h manifestMetadataHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *manifestMetadataHeap) Push(v any)        { *h = append(*h, v.(manifestMetadataCandidate)) }
func (h *manifestMetadataHeap) Pop() any {
	old := *h
	v := old[len(old)-1]
	*h = old[:len(old)-1]
	return v
}

// The list predicate is exactly Go ToLower/Contains on sanitized title. Search
// uses sanitized title+file_name and the existing exact/prefix/contains ranks.
// This is deliberately O(N) IO/CPU (search O(N log K)), not a claim that the
// R02 constant per-page scan budget has been met. Memory is bounded by K.
func selectManifestMetadata(
	ctx context.Context,
	q types.PortalManifestMetadataQuery,
	next func() (manifestMetadataCandidate, bool, error),
) ([]string, int64, error) {
	if !q.Valid() {
		return nil, 0, access.ErrForbidden
	}
	keyword := strings.ToLower(q.Keyword)
	if q.Kind == types.PortalManifestMetadataSearch {
		if err := access.ValidatePortalQuery(q.Keyword); err != nil {
			return nil, 0, err
		}
	}
	ids := make([]string, 0, q.Limit)
	best := manifestMetadataHeap{}
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		candidate, ok, err := next()
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			break
		}
		if candidate.id == "" {
			return nil, 0, access.ErrForbidden
		}
		if q.Kind == types.PortalManifestMetadataList && keyword == "" {
			if total >= int64(q.Offset) && len(ids) < q.Limit {
				ids = append(ids, candidate.id)
			}
			total++
			continue // No title hydration/sanitization outside the selected page.
		}
		title, err := access.SanitizePortalText(candidate.title)
		if err != nil {
			return nil, 0, err
		}
		title = strings.ToLower(title)
		match := keyword == "" || strings.Contains(title, keyword)
		if q.Kind == types.PortalManifestMetadataSearch {
			file, err := access.SanitizePortalText(candidate.file)
			if err != nil {
				return nil, 0, err
			}
			file = strings.ToLower(file)
			match = match || strings.Contains(file, keyword)
			candidate.rank = 2
			if strings.HasPrefix(title, keyword) || strings.HasPrefix(file, keyword) {
				candidate.rank = 1
			}
			if title == keyword || file == keyword {
				candidate.rank = 0
			}
		}
		if !match {
			continue
		}
		candidate.title, candidate.file = "", "" // Only ID/rank/time survive in the bounded heap.
		if q.Kind == types.PortalManifestMetadataList {
			if total >= int64(q.Offset) && len(ids) < q.Limit {
				ids = append(ids, candidate.id)
			}
		} else if best.Len() < q.Limit {
			heap.Push(&best, candidate)
		} else if manifestMetadataBefore(candidate, best[0]) {
			best[0] = candidate
			heap.Fix(&best, 0)
		}
		total++
	}
	if q.Kind == types.PortalManifestMetadataSearch {
		sort.Slice(best, func(i, j int) bool { return manifestMetadataBefore(best[i], best[j]) })
		for _, row := range best {
			ids = append(ids, row.id)
		}
	}
	return ids, total, nil
}

// ReadPortalManifestMetadata checks visibility and reads metadata in the same transaction.
func (r *PortalPublishedManifestRepository) ReadPortalManifestMetadata(
	ctx context.Context,
	req types.PortalManifestRequest,
	q types.PortalManifestMetadataQuery,
) (*types.PortalManifestMetadataPage, error) {
	if !q.Valid() {
		return nil, access.ErrForbidden
	}
	page := &types.PortalManifestMetadataPage{Documents: []types.PortalManifestDocumentMetadata{}}
	checked, err := r.readAndConsume(ctx, req, nil, func(tx *gorm.DB, m *types.PortalKBManifest) error {
		selected, total, err := readManifestMetadataIDs(tx, req, q, m.ReadableDocCount)
		if err != nil {
			return err
		}
		if total > m.ReadableDocCount {
			return access.ErrForbidden
		}
		page.Total = total
		if len(selected) == 0 {
			return nil
		} // No empty IN/scope fallback.
		var projected []types.PortalManifestDocumentMetadata
		if err := tx.Raw(`SELECT k.id,k.tenant_id,k.knowledge_base_id,k.title,k.file_name,k.file_type,k.type,
   k.parse_status,k.enable_status,k.created_at,k.updated_at,k.file_hash,
   k.custom_metadata
 FROM knowledges k WHERE k.tenant_id=? AND k.knowledge_base_id=? AND k.id IN ? AND
   k.deleted_at IS NULL AND `+manifestReadable,
			req.TenantID, req.KBID, selected).Scan(&projected).Error; err != nil {
			return err
		}
		byID := make(map[string]types.PortalManifestDocumentMetadata, len(projected))
		for _, row := range projected {
			if _, duplicate := byID[row.ID]; duplicate {
				return access.ErrForbidden
			}
			byID[row.ID] = row
		}
		if len(byID) != len(selected) {
			return access.ErrForbidden
		}
		for _, id := range selected {
			row, ok := byID[id]
			if !ok {
				return access.ErrForbidden
			}
			page.Documents = append(page.Documents, row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	page.Manifest = checked.Manifest
	return page, nil
}

func readManifestMetadataIDs(
	tx *gorm.DB,
	req types.PortalManifestRequest,
	q types.PortalManifestMetadataQuery,
	readable int64,
) ([]string, int64, error) {
	if q.Kind == types.PortalManifestMetadataList && q.Keyword == "" {
		ids := []string{}
		err := tx.Raw("SELECT k.id FROM knowledges k WHERE k.knowledge_base_id=? "+
			"AND k.tenant_id=? AND k.deleted_at IS NULL AND "+manifestReadable+
			" ORDER BY k.id OFFSET ? LIMIT ?",
			req.KBID, req.TenantID, q.Offset, q.Limit).
			Scan(&ids).
			Error
		return ids, readable, err
	}
	columns := "k.id,k.title"
	if q.Kind == types.PortalManifestMetadataSearch {
		columns += ",k.file_name,k.updated_at"
	}
	rows, err := tx.Raw("SELECT "+columns+" FROM knowledges k WHERE k.knowledge_base_id=? "+
		"AND k.tenant_id=? AND k.deleted_at IS NULL AND "+manifestReadable+
		" ORDER BY k.id",
		req.KBID, req.TenantID).
		Rows()
	if err != nil {
		return nil, 0, err
	}
	ids, total, scanErr := selectManifestMetadata(
		tx.Statement.Context,
		q,
		func() (manifestMetadataCandidate, bool, error) {
			if !rows.Next() {
				return manifestMetadataCandidate{}, false, rows.Err()
			}
			var row manifestMetadataCandidate
			var title, file sql.NullString
			var updated sql.NullTime
			var readErr error
			if q.Kind == types.PortalManifestMetadataSearch {
				readErr = rows.Scan(&row.id, &title, &file, &updated)
			} else {
				readErr = rows.Scan(&row.id, &title)
			}
			row.title, row.file, row.updated = title.String, file.String, updated.Time
			return row, true, readErr
		},
	)
	if err := errors.Join(scanErr, rows.Err(), rows.Close()); err != nil {
		return nil, 0, err
	}
	return ids, total, nil
}
