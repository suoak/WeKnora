package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// ContentTimeRepository is a narrow optional read-only extension for
// presentation clock metadata. It does not replace or broaden
// interfaces.KnowledgeRepository.
type ContentTimeRepository interface {
	ContentTimesForDocuments(
		ctx context.Context, keys []types.DocumentContentClockKey,
	) (map[types.DocumentContentClockKey]types.DocumentContentClock, error)
}

var errInvalidContentClockKey = errors.New("invalid document content clock key")

type documentContentClockRow struct {
	KnowledgeID           string
	KnowledgeBaseID       string
	TenantID              uint64
	KnowledgeClockAt      *time.Time
	PersonalClockAt       *time.Time
	KnowledgeClockRemoved bool
	CreatedAt             *time.Time
	Channel               string
	PersonalReceived      bool
	PersonalPublished     bool
}

// validContentClockTime rejects absent and zero-year timestamps; neither is a
// defensible content time.
func validContentClockTime(at *time.Time) *time.Time {
	if at == nil || at.IsZero() {
		return nil
	}
	utc := at.UTC()
	if utc.Year() <= 1 {
		return nil
	}
	return &utc
}

// latestContentClockTime selects the latest defensible event across the
// current-KB-bound personal publication and knowledge entries.
func latestContentClockTime(first, second *time.Time) *time.Time {
	left, right := validContentClockTime(first), validContentClockTime(second)
	if left == nil {
		return right
	}
	if right != nil && right.After(*left) {
		return right
	}
	return left
}

// ContentTimesForDocuments resolves document content clocks in one bounded
// batch over exact caller-selected authorized keys. Observed per-document
// event times win; otherwise the live document's own nonzero created_at is
// exposed with explicit document_added provenance. Personal rows require both
// a non-removed personal publication entry in the current KB and the existing
// published receipt contract, then choose the latest non-removed event across
// that publication and the current-KB knowledge entry; uncommitted staging is
// never a clock source. Absent or zero timestamps produce no clock.
func (r *knowledgeRepository) ContentTimesForDocuments(
	ctx context.Context,
	keys []types.DocumentContentClockKey,
) (map[types.DocumentContentClockKey]types.DocumentContentClock, error) {
	out := make(map[types.DocumentContentClockKey]types.DocumentContentClock, len(keys))
	if len(keys) == 0 || !r.documentDocuments || types.IsContentTimeMetadataOnlyContext(ctx) {
		return out, nil
	}
	unique := make([]types.DocumentContentClockKey, 0, len(keys))
	seen := make(map[types.DocumentContentClockKey]bool, len(keys))
	for _, key := range keys {
		if key.KnowledgeID == "" || key.KnowledgeBaseID == "" || key.TenantID == 0 {
			return nil, errInvalidContentClockKey
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, key)
	}
	if len(unique) > 512 {
		return nil, errInvalidContentClockKey
	}

	const batchSize = 128
	rows := make([]documentContentClockRow, 0, len(unique))
	for start := 0; start < len(unique); start += batchSize {
		end := min(start+batchSize, len(unique))
		batch := unique[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)*3+1)
		for i, key := range batch {
			placeholders[i] = "(?,?,?)"
			args = append(args, key.TenantID, key.KnowledgeBaseID, key.KnowledgeID)
		}
		knowledgeClockExpr := "NULL"
		personalClockExpr := "NULL"
		knowledgeClockRemovedExpr := "0"
		personalReceivedExpr, personalPublishedExpr := "0", "0"
		personalArgs := 0
		if r.documentContentClocks {
			knowledgeClockExpr = `(SELECT clock.changed_at FROM knowledge_content_clocks clock
   WHERE clock.entry_id='knowledge:'||k.id
   AND clock.knowledge_base_id=k.knowledge_base_id AND clock.removed=false)`
			personalClockExpr = `(SELECT clock.changed_at FROM knowledge_content_clocks clock
   WHERE clock.entry_id='personal:'||k.id
   AND clock.knowledge_base_id=k.knowledge_base_id AND clock.removed=false)`
			knowledgeClockRemovedExpr = `CASE WHEN EXISTS(SELECT 1 FROM knowledge_content_clocks clock
   WHERE clock.entry_id='knowledge:'||k.id
   AND clock.knowledge_base_id=k.knowledge_base_id AND clock.removed=true) THEN 1 ELSE 0 END`
			personalReceivedExpr = `EXISTS(SELECT 1 FROM knowledge_content_clocks publication
   WHERE publication.entry_id='personal:'||k.id AND publication.knowledge_base_id=k.knowledge_base_id
   AND publication.removed=false)`
		}
		if r.documentTaskPendingOps {
			personalPublishedExpr = `EXISTS(SELECT 1 FROM task_pending_ops receipt
   WHERE receipt.scope=? AND receipt.scope_id=k.id AND receipt.tenant_id=k.tenant_id
   AND receipt.op='published'
   AND COALESCE(receipt.payload->>'knowledge_base_id','')=k.knowledge_base_id
   AND NOT EXISTS(SELECT 1 FROM task_pending_ops other
      WHERE other.scope=receipt.scope AND other.scope_id=receipt.scope_id
      AND other.id<>receipt.id))`
			personalArgs = 1
		}
		query := fmt.Sprintf(`SELECT k.id AS knowledge_id,k.knowledge_base_id AS knowledge_base_id,
k.tenant_id AS tenant_id,k.created_at AS created_at,COALESCE(k.channel,'') AS channel,
%s AS knowledge_clock_at,%s AS personal_clock_at,%s AS knowledge_clock_removed,
%s AS personal_received,%s AS personal_published
FROM knowledges k JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id
AND kb.tenant_id=k.tenant_id AND kb.deleted_at IS NULL
WHERE k.deleted_at IS NULL AND (k.tenant_id,k.knowledge_base_id,k.id) IN (%s)`,
			knowledgeClockExpr, personalClockExpr, knowledgeClockRemovedExpr,
			personalReceivedExpr, personalPublishedExpr, strings.Join(placeholders, ","))
		queryArgs := make([]any, 0, len(args)+personalArgs)
		if personalArgs == 1 {
			queryArgs = append(queryArgs, types.PersonalExactReceiptScope)
		}
		queryArgs = append(queryArgs, args...)
		var batchRows []documentContentClockRow
		if err := r.db.WithContext(ctx).Raw(query, queryArgs...).Scan(&batchRows).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batchRows...)
	}
	for _, row := range rows {
		key := types.DocumentContentClockKey{
			KnowledgeID: row.KnowledgeID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: row.TenantID,
		}
		var eventAt *time.Time
		if row.Channel == "feishu_personal" {
			if !row.PersonalReceived || !row.PersonalPublished {
				// Staging, unpublished or removed personal content conveys no clock.
				continue
			}
			knowledgeEvent := row.KnowledgeClockAt
			if row.KnowledgeClockRemoved {
				knowledgeEvent = nil
			}
			eventAt = latestContentClockTime(row.PersonalClockAt, knowledgeEvent)
		} else {
			if row.KnowledgeClockRemoved {
				// A removed logical entry is not a live content event.
				continue
			}
			eventAt = validContentClockTime(row.KnowledgeClockAt)
		}
		if eventAt != nil {
			out[key] = types.DocumentContentClock{
				ContentUpdatedAt: eventAt, ContentUpdatedAtSource: types.ContentUpdatedAtSourceContentChange,
			}
			continue
		}
		created := validContentClockTime(row.CreatedAt)
		if created == nil {
			continue
		}
		out[key] = types.DocumentContentClock{
			ContentUpdatedAt: created, ContentUpdatedAtSource: types.ContentUpdatedAtSourceDocumentAdded,
		}
	}
	return out, nil
}

var _ ContentTimeRepository = (*knowledgeRepository)(nil)
