package repository

import (
	"context"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// ListPortalMCPCandidatesForSubject narrows parameterless personal MCP
// enumeration to a superset of candidates that may be authorized for the
// authenticated subject. It never grants access: every returned candidate still
// requires the existing live snapshot, policy and credential checks.
//
// The superset contains active member/key-scope tenants, portal-published
// tenants when the key carries enterprise_retrieve, and KBs reachable through
// organization shares or shared agents from any of the subject's active
// workspaces. Any lookup error falls back to the unfiltered directory so an
// optimization failure can never broaden or narrow authorization decisions.
func (r *EnterpriseAccessRepository) ListPortalMCPCandidatesForSubject(
	ctx context.Context, userID string, scope types.TenantAPIKeyScope,
) ([]access.PortalKBDescriptor, error) {
	fallback := func() ([]access.PortalKBDescriptor, error) {
		return r.ListPortalMCPCandidates(ctx)
	}
	if r == nil || r.db == nil || strings.TrimSpace(userID) == "" || scope.KeyID == 0 ||
		scope.ScopeType != types.APIKeyScopeUserMCP || scope.FullAccess {
		return fallback()
	}

	tenants := map[uint64]struct{}{}
	var memberTenants []uint64
	if err := r.db.WithContext(ctx).Table("tenant_members m").
		Joins("JOIN tenants t ON t.id=m.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
		Where("m.user_id=? AND m.status=? AND m.deleted_at IS NULL", userID, string(types.TenantMemberStatusActive)).
		Distinct("m.tenant_id").Pluck("m.tenant_id", &memberTenants).Error; err != nil {
		return fallback()
	}
	for _, tenant := range memberTenants {
		tenants[tenant] = struct{}{}
	}

	var scopeTenants []uint64
	if err := r.db.WithContext(ctx).Table("api_key_tenant_scopes s").
		Joins("JOIN tenants t ON t.id=s.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
		Where("s.api_key_id=?", scope.KeyID).
		Distinct("s.tenant_id").Pluck("s.tenant_id", &scopeTenants).Error; err != nil {
		return fallback()
	}
	subjectTenants := append([]uint64(nil), memberTenants...)
	for _, tenant := range scopeTenants {
		tenants[tenant] = struct{}{}
		subjectTenants = append(subjectTenants, tenant)
	}

	// Published public reads do not require membership in the target KB's
	// tenant, only a live enterprise_retrieve capability and the existing
	// published-default checks. Keep those tenants as a broad superset.
	if scope.HasCapability(types.APIKeyCapabilityEnterpriseRetrieve) {
		var publishedTenants []uint64
		if err := r.db.WithContext(ctx).Table("tenant_portal_configs pc").
			Joins("JOIN tenants t ON t.id=pc.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
			Where("pc.status='published'").
			Distinct("pc.tenant_id").Pluck("pc.tenant_id", &publishedTenants).Error; err != nil {
			return fallback()
		}
		for _, tenant := range publishedTenants {
			tenants[tenant] = struct{}{}
		}
	}

	var sharedKBIDs []string
	if len(subjectTenants) > 0 {
		if err := r.db.WithContext(ctx).Table("kb_shares s").
			Joins("JOIN organizations o ON o.id=s.organization_id AND o.deleted_at IS NULL").
			Joins("JOIN organization_tenant_members src "+
				"ON src.organization_id=s.organization_id AND src.tenant_id=s.source_tenant_id").
			Joins("JOIN organization_tenant_members dst ON dst.organization_id=s.organization_id").
			Where("s.deleted_at IS NULL AND dst.tenant_id IN ?", subjectTenants).
			Distinct("s.knowledge_base_id").Pluck("s.knowledge_base_id", &sharedKBIDs).Error; err != nil {
			return fallback()
		}
		var agentTenants []uint64
		if err := r.db.WithContext(ctx).Table("agent_shares a").
			Joins("JOIN organizations o ON o.id=a.organization_id AND o.deleted_at IS NULL").
			Joins("JOIN organization_tenant_members src "+
				"ON src.organization_id=a.organization_id AND src.tenant_id=a.source_tenant_id").
			Joins("JOIN organization_tenant_members dst ON dst.organization_id=a.organization_id").
			Joins("JOIN custom_agents ca ON ca.id=a.agent_id "+
				"AND ca.tenant_id=a.source_tenant_id AND ca.deleted_at IS NULL").
			Where("a.deleted_at IS NULL AND dst.tenant_id IN ?", subjectTenants).
			Distinct("a.source_tenant_id").Pluck("a.source_tenant_id", &agentTenants).Error; err != nil {
			return fallback()
		}
		for _, tenant := range agentTenants {
			tenants[tenant] = struct{}{}
		}
	}

	tenantList := make([]uint64, 0, len(tenants))
	for tenant := range tenants {
		tenantList = append(tenantList, tenant)
	}
	if len(tenantList) == 0 && len(sharedKBIDs) == 0 {
		return []access.PortalKBDescriptor{}, nil
	}
	rows := []access.PortalKBDescriptor{}
	query := r.db.WithContext(ctx).Table("knowledge_bases kb").
		Select("kb.tenant_id,kb.id,kb.name,t.name AS space_name,kb.embedding_model_id,kb.indexing_strategy,kb.type").
		Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
		Where("kb.deleted_at IS NULL AND kb.is_temporary=false AND kb.type='document'")
	switch {
	case len(tenantList) > 0 && len(sharedKBIDs) > 0:
		query = query.Where("(kb.tenant_id IN ? OR kb.id IN ?)", tenantList, sharedKBIDs)
	case len(tenantList) > 0:
		query = query.Where("kb.tenant_id IN ?", tenantList)
	default:
		query = query.Where("kb.id IN ?", sharedKBIDs)
	}
	err := query.Order("kb.tenant_id,kb.id").Find(&rows).Error
	return rows, err
}
