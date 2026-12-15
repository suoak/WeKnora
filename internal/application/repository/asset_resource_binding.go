package repository

import "context"

// CheckKnowledgeResourceBinding verifies the exact persisted document owner.
// Trashed rows remain eligible for internal integrity checks, not body reads.
func (r *resourceRepository) CheckKnowledgeResourceBinding(
	ctx context.Context, tenant uint64, kb, knowledge, resource string,
) (bool, error) {
	if tenant == 0 || kb == "" || knowledge == "" || resource == "" {
		return false, nil
	}
	var count int64
	err := r.db.WithContext(ctx).Table("resource_bindings b").
		Joins("JOIN knowledges k ON k.id=b.owner_id AND k.tenant_id=b.tenant_id").
		Where("b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? AND b.resource_id=?",
			tenant, knowledge, resource).
		Where("k.knowledge_base_id=?", kb).Count(&count).Error
	return count > 0, err
}
