package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// Durable page repair identities survive a lost Redis trigger and do not own
// a parse slot. The existing ingest consumer re-proves all contributing sources
// and resolves the exact hold only alongside its replacement page transaction.
func dispatchAssetWikiRepairs(ctx context.Context, db *gorm.DB, task interfaces.TaskEnqueuer) {
	if task == nil {
		return
	}
	var scopes []struct {
		TenantID uint64
		ScopeID  string
	}
	err := db.WithContext(ctx).Table("task_pending_ops p").Select("p.tenant_id,p.scope_id").
		Joins("JOIN knowledge_bases kb ON kb.id=p.scope_id AND kb.tenant_id=p.tenant_id AND kb.deleted_at IS NULL").
		Where("p.scope='wiki_asset_repair' AND p.task_type='wiki:ingest' AND p.op='repair'").
		Where("EXISTS(SELECT 1 FROM task_pending_ops live WHERE live.tenant_id=p.tenant_id AND live.scope_id=p.scope_id AND live.scope='knowledge_base' AND live.task_type='wiki:ingest')").
		Group("p.tenant_id,p.scope_id").Order("p.tenant_id,p.scope_id").Limit(100).Scan(&scopes).Error
	if err != nil {
		logger.Warnf(ctx, "asset Wiki repair dispatch scan failed: %v", err)
		return
	}
	for _, scope := range scopes {
		if err := enqueueWikiIngestTrigger(ctx, task, scope.TenantID, scope.ScopeID); err != nil {
			logger.Warnf(ctx, "asset Wiki repair trigger failed: %v", err)
		}
	}
}
