package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// readUserMCPTenantScope is an uncalled private fixed read body for a future
// reviewed owner. It uses only the supplied database handle and context; it
// does not look up the repository root handle, create or finish a transaction,
// accept a callback, build dynamic queries, or return a database or grant.
// It owns no transaction lifecycle and attests no transaction provenance or
// permission; the caller remains responsible for any transaction and its
// completion.
//
// The parent-then-child sequence matches the ordinary native
// GetUserMCPTenantScope read with automatic Preload on the same state,
// including GORM v1.31.1 Preload's zero-primary-key early return (no child
// query and the association left nil unless the selected filter allocates its
// own slice). It deliberately loads the complete child association for the
// exact parent ID without a new projection, ordering, cap, or deduplication.
func readUserMCPTenantScope(
	ctx context.Context, db *gorm.DB, keyID, tenantID uint64,
) (*types.APIKeyTenantScope, error) {
	return readUserMCPTenantScopeBody(ctx, db, keyID, tenantID, func(q *gorm.DB) *gorm.DB { return q.WithContext(ctx) })
}

// readUserMCPTenantScopeIssued runs the same fixed body on the exact
// context-bound view issued by the private enabled Key facade. The issued view
// already carries the caller context, so every fixed query derives from it and
// retains its exact Config domain; no WithContext Config copy is created.
func readUserMCPTenantScopeIssued(
	ctx context.Context, view *gorm.DB, keyID, tenantID uint64,
) (*types.APIKeyTenantScope, error) {
	return readUserMCPTenantScopeBody(ctx, view, keyID, tenantID, func(q *gorm.DB) *gorm.DB { return q })
}

func readUserMCPTenantScopeBody(
	ctx context.Context, db *gorm.DB, keyID, tenantID uint64, apply func(*gorm.DB) *gorm.DB,
) (*types.APIKeyTenantScope, error) {
	// Preserve the persisted mode read and its raw error identity.
	var live struct{ PersonalScopeMode string }
	modeQuery, modeMaterial, err := prepareNativeEnabledMaterial(apply(db).Table("tenant_api_keys").
		Select("personal_scope_mode").Where("id=?", keyID), types.NativeEnabledKeyMode)
	if err != nil {
		return nil, err
	}
	if err := modeMaterial.finish(modeQuery.Take(&live)); err != nil {
		return nil, err
	}
	if live.PersonalScopeMode == "dynamic_all" {
		var count int64
		err := apply(db).Table("tenant_api_keys k").
			Joins("JOIN users u ON u.id=k.owner_user_id AND u.deleted_at IS NULL AND u.is_active=true").
			Joins("JOIN tenant_members m ON m.user_id=u.id AND m.tenant_id=? AND m.status='active' AND m.deleted_at IS NULL", tenantID).
			Joins("JOIN tenants t ON t.id=m.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
			Where("k.id=? AND k.scope_type='user_mcp' AND k.full_access=false AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at>?)", keyID, time.Now().UTC()).
			Count(&count).Error
		if err != nil {
			return nil, err
		}
		if count != 1 {
			return nil, ErrTenantAPIKeyNotFound
		}
		return &types.APIKeyTenantScope{
			APIKeyID:    keyID,
			TenantID:    tenantID,
			KBScopeMode: types.APIKeyKBScopeAll,
		}, nil
	}
	if live.PersonalScopeMode != "" && live.PersonalScopeMode != "fixed" {
		return nil, ErrTenantAPIKeyNotFound
	}

	var scope types.APIKeyTenantScope
	parentQuery, parentMaterial, err := prepareNativeEnabledMaterial(apply(db).
		Where("api_key_id=? AND tenant_id=?", keyID, tenantID), types.NativeEnabledKeyParent)
	if err != nil {
		return nil, err
	}
	err = parentMaterial.finish(parentQuery.First(&scope))
	if parentMaterial.missing(err) {
		return nil, ErrTenantAPIKeyNotFound
	}
	if err != nil {
		return nil, err
	}

	// GORM's Preload returns before any child query or has-many initialization
	// when the parent primary key is zero, so do not load children in that case.
	if scope.ID != 0 {
		childQuery, childMaterial, err := prepareNativeEnabledMaterial(apply(db).
			Model(&types.APIKeyKnowledgeBaseScope{}).
			Where(clause.IN{
				Column: clause.Column{Table: clause.CurrentTable, Name: "api_key_tenant_scope_id"},
				Values: []interface{}{scope.ID},
			}), types.NativeEnabledKeyChildren)
		if err != nil {
			return nil, err
		}
		if err := childMaterial.finish(childQuery.Find(&scope.KnowledgeBases)); err != nil {
			// The original method tests errors.Is(err, gorm.ErrRecordNotFound)
			// on the combined First-with-Preload operation, so a child Find or
			// Rows error matching that sentinel crosses the same mapping boundary.
			if childMaterial.missing(err) {
				return nil, ErrTenantAPIKeyNotFound
			}
			return nil, err
		}
	}

	// Only the selected filter allocates a fresh empty slice; all-mode and
	// zero-parent-ID results retain the association shape produced above.
	if scope.KBScopeMode == types.APIKeyKBScopeSelected {
		active := make([]types.APIKeyKnowledgeBaseScope, 0, len(scope.KnowledgeBases))
		for _, kbScope := range scope.KnowledgeBases {
			if kbScope.SourceType != types.APIKeyKBSourceShared {
				active = append(active, kbScope)
				continue
			}
			if kbScope.KBShareID == nil {
				continue
			}
			var count int64
			queryErr := apply(db).Table("kb_shares AS ks").
				Joins("JOIN organization_tenant_members otm ON otm.organization_id = ks.organization_id AND otm.tenant_id = ?", tenantID).
				Joins("JOIN organizations o ON o.id = ks.organization_id AND o.deleted_at IS NULL").
				Joins("JOIN knowledge_bases kb ON kb.id = ks.knowledge_base_id AND kb.deleted_at IS NULL").
				Where("ks.id = ? AND ks.knowledge_base_id = ? AND ks.deleted_at IS NULL", *kbScope.KBShareID, kbScope.KnowledgeBaseID).
				Count(&count).Error
			if queryErr != nil {
				return nil, queryErr
			}
			if count > 0 {
				active = append(active, kbScope)
			}
		}
		scope.KnowledgeBases = active
	}
	return &scope, nil
}
