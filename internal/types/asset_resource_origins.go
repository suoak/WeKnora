package types

import "gorm.io/gorm"

// KnowledgeResourceOrigins excludes only immutable retention bindings for the
// same proved document. Governance holds are not another serving origin; an
// unrelated document's binding or retention must still fail exact-source checks.
func KnowledgeResourceOrigins(db *gorm.DB, tenant uint64, knowledge string) *gorm.DB {
	if !AssetLifecycleGuardsEnabled(db) {
		return db
	}
	return db.Where(`NOT (owner_type='knowledge_asset' AND tenant_id=? AND
(owner_id=? OR EXISTS(SELECT 1 FROM knowledge_trash_records origin_trash
WHERE origin_trash.id=resource_bindings.owner_id AND origin_trash.tenant_id=? AND origin_trash.knowledge_id=?)))`,
		tenant, "active:"+knowledge, tenant, knowledge)
}
