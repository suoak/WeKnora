package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// ListWebPortalCandidates discovers bounded published, nonprivate identities.
// The authenticated resolver performs employee admission before calling this
// method; every candidate still needs an independent live public read grant.
func (r *EnterpriseAccessRepository) ListWebPortalCandidates(ctx context.Context,
	requested []string, limit int,
) ([]access.PortalKBDescriptor, bool, error) {
	if limit < 1 || limit > 128 {
		return nil, false, access.ErrForbidden
	}
	q := r.db.WithContext(ctx).Table("knowledge_bases kb").
		Select("kb.tenant_id,kb.id,kb.name,t.name AS space_name,kb.embedding_model_id,kb.indexing_strategy,kb.type").
		Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
		Joins("JOIN tenant_portal_configs pc ON pc.tenant_id=t.id AND pc.status='published'").
		Where("kb.deleted_at IS NULL AND kb.is_temporary=false AND kb.type='document'").
		Where("NOT EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=kb.id)")
	if requested != nil {
		if len(requested) == 0 {
			return []access.PortalKBDescriptor{}, false, nil
		}
		q = q.Where("kb.id IN ?", requested)
	}
	var rows []access.PortalKBDescriptor
	if err := q.Order("kb.tenant_id,kb.id").Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, false, err
	}
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	return rows, truncated, nil
}

// ListWebSharedCandidates returns only identity metadata through an actually
// admitted recipient. Canonical KB preloads cannot erase healthy candidates.
// ResolveWebSharedRead must freshly prove each returned identity before use.
func (r *EnterpriseAccessRepository) ListWebSharedCandidates(ctx context.Context,
	ws *access.WebWorkspaceAccess, recipient uint64, requested string, limit int,
) ([]*types.KnowledgeBase, bool, error) {
	if ws == nil || limit < 1 || limit > 128 {
		return nil, false, access.ErrForbidden
	}
	if err := ws.Revalidate(ctx); err != nil {
		return nil, false, err
	}
	workspace, ok := ws.Workspace(recipient)
	if !ok || !workspace.ReadOnly() {
		return nil, false, access.ErrForbidden
	}
	q := r.db.WithContext(ctx).Table("kb_shares s").
		Select("DISTINCT b.id,b.tenant_id,b.type").
		Joins("JOIN knowledge_bases b ON b.id=s.knowledge_base_id AND b.tenant_id=s.source_tenant_id").
		Joins("JOIN tenants owner ON owner.id=b.tenant_id AND owner.status='active' AND owner.deleted_at IS NULL").
		Joins("JOIN organizations org ON org.id=s.organization_id AND org.deleted_at IS NULL").
		Joins("JOIN organization_tenant_members src ON src.organization_id=org.id AND src.tenant_id=b.tenant_id").
		Joins("JOIN organization_tenant_members dst ON dst.organization_id=org.id AND dst.tenant_id=?", recipient).
		Joins("JOIN tenant_members author ON author.user_id=s.shared_by_user_id AND author.tenant_id=b.tenant_id").
		Joins("JOIN users u ON u.id=author.user_id AND u.is_active=true AND u.deleted_at IS NULL").
		Where("b.deleted_at IS NULL AND b.is_temporary=false AND b.type='document' AND s.deleted_at IS NULL").
		Where("author.status='active' AND author.deleted_at IS NULL").
		Where("author.role IN ('owner','admin') OR (author.role='contributor' AND b.creator_id=author.user_id)").
		Where("s.permission IN ('viewer','editor','admin') AND dst.role IN ('viewer','editor','admin')").
		Where("NOT EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=b.id AND p.owner_id<>?)", ws.Caller().UserID)
	if predicate := types.EvaluationCorpusSQL(r.db, "b.id", "?", "?"); predicate != "" {
		tenant, kb := types.EvaluationCorpusAccess(ctx)
		q = q.Where(predicate, kb, tenant)
	}
	if requested != "" {
		q = q.Where("b.id=?", requested)
	}
	var candidates []struct {
		ID       string
		TenantID uint64
		Type     string
	}
	if err := q.Order("b.tenant_id,b.id").Limit(limit + 1).Find(&candidates).Error; err != nil {
		return nil, false, err
	}
	if err := ws.Revalidate(ctx); err != nil {
		return nil, false, err
	}
	truncated := len(candidates) > limit
	if truncated {
		candidates = candidates[:limit]
	}
	rows := make([]*types.KnowledgeBase, 0, len(candidates))
	for _, candidate := range candidates {
		rows = append(rows, &types.KnowledgeBase{ID: candidate.ID, TenantID: candidate.TenantID, Type: candidate.Type})
	}
	return rows, truncated, nil
}
