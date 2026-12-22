package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// detectContentClockFlags checks optional clock schema once at repository
// construction. Callers that build missing tables later are intentionally not
// re-detected per query or per row.
func detectContentClockFlags(db *gorm.DB) (clocks, documents, entries bool) {
	if db == nil {
		return false, false, false
	}
	return db.Migrator().HasTable("knowledge_base_content_clocks"),
		db.Migrator().HasColumn("knowledges", "created_at") &&
			db.Migrator().HasColumn("knowledges", "tenant_id") &&
			db.Migrator().HasColumn("knowledges", "channel") &&
			db.Migrator().HasColumn("knowledges", "deleted_at"),
		db.Migrator().HasTable("knowledge_content_clocks")
}

// contentClockProjection returns the shared authorized KB clock projection.
// It is reusable by repositories that hydrate KnowledgeBase through a preload.
func contentClockProjection(clocks, documents, entries bool) (string, bool) {
	if !clocks && !documents {
		return "", false
	}
	clock, added := nativeContentClockExpressions(clocks, documents, entries)
	return `knowledge_bases.*, ` + clock + ` AS content_updated_at,
   ` + added + ` AS latest_document_added_at`, true
}

// Project timestamps in the existing authorized KB query. A known content event
// wins; historical rows fall back to the latest live document addition with an
// explicit provenance marker. Personal staging conveys no publication grant.
func (r *knowledgeBaseRepository) contentClockQuery(ctx context.Context) *gorm.DB {
	query := r.db.WithContext(ctx)
	if projection, ok := contentClockProjection(r.contentClocks, r.contentDocuments, r.contentEntries); ok {
		return query.Select(projection)
	}
	return query
}

func nativeContentClockExpressions(clocks, documents, entries bool) (clock, added string) {
	return types.NativeWikiNamespaceD1ContentClockExpressions(clocks, documents, entries)
}

func nativeContentClockVisibility(entries bool) string {
	return types.NativeWikiNamespaceD1ContentClockVisibility(entries)
}
