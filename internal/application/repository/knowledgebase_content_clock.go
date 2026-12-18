package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Project timestamps in the existing authorized KB query. A known content event
// wins; historical rows fall back to the latest live document addition with an
// explicit provenance marker. Personal staging conveys no publication grant.
func (r *knowledgeBaseRepository) contentClockQuery(ctx context.Context) *gorm.DB {
	query := r.db.WithContext(ctx)
	clock, added := nativeContentClockExpressions(r.contentClocks, r.contentDocuments, r.contentEntries)
	if r.contentClocks || r.contentDocuments {
		return query.Select(`knowledge_bases.*, ` + clock + ` AS content_updated_at,
   ` + added + ` AS latest_document_added_at`)
	}
	return query
}

func nativeContentClockExpressions(clocks, documents, entries bool) (clock, added string) {
	return types.NativeWikiNamespaceD1ContentClockExpressions(clocks, documents, entries)
}

func nativeContentClockVisibility(entries bool) string {
	return types.NativeWikiNamespaceD1ContentClockVisibility(entries)
}
