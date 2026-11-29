package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// currentSharedKeyScopes replaces the selected-scope per-KB COUNT JOIN with
// deduplicated, bounded set JOINs. Every call reads current share/org/KB state;
// no permission or negative result is reused across authorization boundaries.
func (r *tenantAPIKeyRepository) currentSharedKeyScopes(
	ctx context.Context,
	tenant uint64,
	scopes []types.APIKeyKnowledgeBaseScope,
) ([]types.APIKeyKnowledgeBaseScope, error) {
	ids := []string{}
	seen := map[string]bool{}
	for _, s := range scopes {
		if s.SourceType == types.APIKeyKBSourceShared && s.KBShareID != nil && !seen[*s.KBShareID] {
			ids = append(ids, *s.KBShareID)
			seen[*s.KBShareID] = true
		}
	}
	type binding struct {
		ID              string
		KnowledgeBaseID string
	}
	alive := map[binding]bool{}
	for start := 0; start < len(ids); start += 200 {
		var rows []binding
		if err := r.db.WithContext(ctx).Table("kb_shares AS ks").Select("DISTINCT ks.id,ks.knowledge_base_id").
			Joins("JOIN organization_tenant_members otm ON "+
				"otm.organization_id=ks.organization_id AND otm.tenant_id=?", tenant).
			Joins("JOIN organizations o ON o.id=ks.organization_id AND o.deleted_at IS NULL").
			Joins("JOIN knowledge_bases kb ON kb.id=ks.knowledge_base_id AND kb.deleted_at IS NULL").
			Where("ks.id IN ? AND ks.deleted_at IS NULL", ids[start:min(start+200, len(ids))]).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			alive[row] = true
		}
	}
	active := make([]types.APIKeyKnowledgeBaseScope, 0, len(scopes))
	for _, s := range scopes {
		if s.SourceType != types.APIKeyKBSourceShared ||
			s.KBShareID != nil && alive[binding{*s.KBShareID, s.KnowledgeBaseID}] {
			active = append(active, s)
		}
	}
	return active, nil
}
