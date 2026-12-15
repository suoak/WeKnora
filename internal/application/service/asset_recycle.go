package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// AssetRecycleQuery scopes the current-authority metadata projection.
type AssetRecycleQuery struct {
	Scope, KBID, Search string
	Page, PageSize      int
}

// AssetRecycleEntry separates governance metadata from sensitive content authority.
type AssetRecycleEntry struct {
	ID               string               `json:"id"`
	KnowledgeID      string               `json:"knowledge_id"`
	KnowledgeBaseID  string               `json:"knowledge_base_id"`
	TenantID         uint64               `json:"tenant_id"`
	Title            string               `json:"title"`
	ActorID          string               `json:"actor_id"`
	Reason           string               `json:"reason"`
	TrashedAt        time.Time            `json:"trashed_at"`
	State            assetlifecycle.State `json:"state"`
	Version          int64                `json:"version"`
	MetadataRedacted bool                 `json:"metadata_redacted"`
	CanRestore       bool                 `json:"can_restore"`
}

// AssetRecyclePage paginates only records the caller may currently govern.
type AssetRecyclePage struct {
	Items    []AssetRecycleEntry `json:"items"`
	Total    int64               `json:"total"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"page_size"`
}

// List applies current KB management permission before pagination/counting.
// Governance authorization never grants body, attachment or download access.
func (s *AssetLifecycleService) List(ctx context.Context, query AssetRecycleQuery) (*AssetRecyclePage, error) {
	if query.Page < 1 {
		query.Page = 1
	}
	if query.PageSize < 1 || query.PageSize > 100 {
		query.PageSize = 20
	}
	if query.Page > 1000000 || len(query.Search) > 200 {
		return nil, ErrInvalidAssetRequest
	}
	caller := types.CallerFromContext(ctx)
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID != caller.UserID {
		return nil, access.ErrUnauthorized
	}
	var user assetAccessIdentity
	if err := s.db.WithContext(ctx).Table("users").Select("id,is_active,is_system_admin,updated_at").
		Where("id=? AND deleted_at IS NULL", principal.ID).Take(&user).Error; err != nil || !user.IsActive {
		return nil, access.ErrUnauthorized
	}
	var member types.TenantMember
	err := s.db.WithContext(ctx).Where("user_id=? AND tenant_id=? AND status='active' AND deleted_at IS NULL",
		caller.UserID, caller.TenantID).Take(&member).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	memberActive := err == nil
	liveCaller := caller
	liveCaller.Role = member.Role
	ctx = types.WithLegacyReadScope(types.WithCaller(ctx, liveCaller))
	if query.Scope == "" {
		query.Scope = "mine"
	}
	if query.Scope != "mine" && query.Scope != "space" && query.Scope != "enterprise" {
		return nil, ErrInvalidAssetRequest
	}
	if query.Scope == "enterprise" && !user.IsSystemAdmin {
		return nil, access.ErrForbidden
	}
	spaceAdmin := member.Role.HasPermission(types.TenantRoleAdmin) && err == nil
	if query.Scope == "space" && !spaceAdmin {
		return nil, access.ErrForbidden
	}
	base := func() *gorm.DB {
		db := s.db.WithContext(ctx).Table("knowledge_trash_records tr").
			Joins("JOIN knowledges k ON k.id=tr.knowledge_id AND k.tenant_id=tr.tenant_id").
			Joins("JOIN knowledge_bases kb ON kb.id=tr.knowledge_base_id AND kb.tenant_id=tr.tenant_id").
			Joins("JOIN knowledge_asset_lifecycles a ON a.knowledge_id=k.id AND a.tenant_id=k.tenant_id").
			Joins("LEFT JOIN feishu_private_kbs p ON p.kb_id=kb.id").
			Where("tr.restored_at IS NULL AND kb.deleted_at IS NULL AND a.state IN ?",
				[]string{"trashed", "restoring", "revoked"})
		switch query.Scope {
		case "mine":
			db = db.Where("tr.actor_id=?", caller.UserID)
		case "space":
			db = db.Where("tr.tenant_id=?", caller.TenantID)
		}
		if query.KBID != "" {
			db = db.Where("tr.knowledge_base_id=?", query.KBID)
		}
		return db
	}
	var candidates []struct {
		ID, PrivateOwnerID string
		TenantID           uint64
	}
	if err := base().Select("DISTINCT kb.id,kb.tenant_id,COALESCE(p.owner_id,'') AS private_owner_id").
		Scan(&candidates).Error; err != nil {
		return nil, err
	}
	var allowed []string
	var readable []string
	for _, kb := range candidates {
		parent := &types.KnowledgeBase{ID: kb.ID, TenantID: kb.TenantID, PrivateOwnerID: kb.PrivateOwnerID}
		// A governance listing grant is independent of the current right to
		// learn document titles, reasons or actors. Reuse the existing live KB
		// read policy, including shares, before projecting any such metadata.
		if memberActive {
			if _, err := access.ResolveKB(ctx, access.KBRequest{Caller: liveCaller}, parent,
				types.OrgRoleViewer, s.access.shares, s.access.agents); err == nil {
				readable = append(readable, kb.ID)
			}
		}
		if query.Scope == "enterprise" || query.Scope == "space" {
			allowed = append(allowed, kb.ID)
			continue
		}
		if kb.TenantID == caller.TenantID && !member.Role.HasPermission(types.TenantRoleContributor) {
			continue
		}
		if !member.Role.HasPermission(types.TenantRoleContributor) {
			continue
		}
		grant, err := access.ResolveKB(ctx, access.KBRequest{Caller: types.CallerFromContext(ctx)}, parent,
			types.OrgRoleEditor, s.access.shares, s.access.agents)
		if err == nil && access.RequireKBWrite(grant.Context(ctx), parent) == nil {
			allowed = append(allowed, kb.ID)
		}
	}
	page := &AssetRecyclePage{Items: []AssetRecycleEntry{}, Page: query.Page, PageSize: query.PageSize}
	if len(allowed) == 0 {
		return page, nil
	}
	metadataAllowed := `(p.owner_id IS NULL OR p.owner_id=?) AND tr.knowledge_base_id IN ? AND NOT EXISTS(
SELECT 1 FROM feishu_legacy_resources lr WHERE lr.tenant_id=tr.tenant_id
AND lr.knowledge_id=k.id AND lr.state IN ('hold','revoked'))`
	if len(readable) == 0 || s.access.document != nil && s.access.document.enabled {
		metadataAllowed = "1=0"
	}
	args := []any{caller.UserID, readable}
	if metadataAllowed == "1=0" {
		args = nil
	}
	if s.db.Name() == "postgres" {
		metadataAllowed += ` AND NOT EXISTS(SELECT 1 FROM data_sources ds
WHERE ds.id=k.metadata->>'datasource_id' AND (ds.legacy_access_state='revoked' OR ds.deleted_at IS NOT NULL))`
	} else {
		metadataAllowed += ` AND NOT EXISTS(SELECT 1 FROM data_sources ds
WHERE ds.id=json_extract(k.metadata,'$.datasource_id')
AND (ds.legacy_access_state='revoked' OR ds.deleted_at IS NOT NULL))`
	}
	filtered := func() *gorm.DB {
		db := base().Where("tr.knowledge_base_id IN ?", allowed)
		if search := strings.TrimSpace(query.Search); search != "" {
			db = db.Where(metadataAllowed, args...).Where(
				"(LOWER(k.title) LIKE ? ESCAPE '\\' OR LOWER(k.file_name) LIKE ? ESCAPE '\\')",
				assetSearchPattern(search), assetSearchPattern(search))
		}
		return db
	}
	if err := filtered().Count(&page.Total).Error; err != nil {
		return nil, err
	}
	columns := `tr.id,tr.knowledge_id,tr.knowledge_base_id,tr.tenant_id,tr.trashed_at,a.state,a.version,
CASE WHEN ` + metadataAllowed + ` THEN COALESCE(NULLIF(k.title,''),k.file_name) ELSE '' END AS title,
CASE WHEN ` + metadataAllowed + ` THEN tr.actor_id ELSE '' END AS actor_id,
CASE WHEN ` + metadataAllowed + ` THEN tr.reason ELSE '' END AS reason,
NOT (` + metadataAllowed + `) AS metadata_redacted`
	var values []any
	for range 4 {
		values = append(values, args...)
	}
	if err := filtered().Select(columns, values...).Order("tr.trashed_at DESC,tr.id").
		Offset((query.Page - 1) * query.PageSize).Limit(query.PageSize).Scan(&page.Items).Error; err != nil {
		return nil, err
	}
	if len(page.Items) > 0 {
		refs := make([]access.ResourceRef, 0, len(page.Items))
		for _, item := range page.Items {
			refs = append(refs, access.ResourceRef{
				TenantID: item.TenantID,
				KBID:     item.KnowledgeBaseID, KnowledgeID: item.KnowledgeID,
			})
		}
		decisions, err := access.NewResourceAuthorizer(s.access).AllowedBatch(ctx, types.ResourceRestore, refs)
		if err != nil {
			return nil, err
		}
		var configured []struct{ KnowledgeBaseID, Settings string }
		if err := s.db.WithContext(ctx).Table("knowledge_asset_policies").
			Select("knowledge_base_id,settings").Where("knowledge_base_id IN ?", allowed).
			Scan(&configured).Error; err != nil {
			return nil, err
		}
		policies := map[string]assetlifecycle.Policy{}
		for _, row := range configured {
			policy := assetlifecycle.DefaultPolicy()
			if err := json.Unmarshal([]byte(row.Settings), &policy); err != nil {
				return nil, err
			}
			if err := policy.Validate(); err != nil {
				return nil, err
			}
			policies[row.KnowledgeBaseID] = policy
		}
		for i := range page.Items {
			item := &page.Items[i]
			policy, configured := policies[item.KnowledgeBaseID]
			if !configured {
				policy = assetlifecycle.DefaultPolicy()
			}
			window, err := policy.RestoreWindowAt(item.TrashedAt, time.Now().UTC())
			if err != nil {
				return nil, err
			}
			ownsSpace := spaceAdmin && caller.TenantID == item.TenantID
			item.CanRestore = decisions[item.KnowledgeID] &&
				(window == assetlifecycle.EmployeeWindow &&
					(item.ActorID == caller.UserID || ownsSpace || user.IsSystemAdmin) ||
					window == assetlifecycle.AdminWindow && user.IsSystemAdmin)
		}
	}
	return page, nil
}

func assetSearchPattern(value string) string {
	return "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").
		Replace(strings.ToLower(value)) + "%"
}
