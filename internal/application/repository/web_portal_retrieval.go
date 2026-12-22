package repository

import (
	"context"
	"reflect"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// WebRetrievalConfig is an internal, allowlisted engine input. It deliberately
// does not embed KnowledgeBase or load any generated/source/connection fields.
type WebRetrievalConfig struct {
	ID               string
	TenantID         uint64
	Type             string
	Name             string
	EmbeddingModelID string
	IndexingStrategy types.IndexingStrategy
	StrategyPresent  bool
	VectorStoreID    *string
	IsTemporary      bool
	PrivateOwnerID   string `gorm:"-"`
}

// WebTextReadNamespace pins native canonical SQL to the same authoritative
// namespace as the policy store; a separate connection/config fails closed.
func (r *EnterpriseAccessRepository) WebTextReadNamespace() any {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Config
}

func (r *EnterpriseAccessRepository) webRetrievalConfig(ctx context.Context,
	tenant uint64, kb, user string,
) (*WebRetrievalConfig, error) {
	if r == nil || r.db == nil || tenant == 0 || kb == "" || user == "" {
		return nil, access.ErrForbidden
	}
	// This classified policy/config projection never selects a KB body and
	// never invokes an administrative metadata marker or relaxes row hooks.
	if err := types.CheckPrivateKBRead(r.db.WithContext(ctx), "", kb); err != nil {
		return nil, err
	}
	var row WebRetrievalConfig
	err := r.db.WithContext(ctx).Table("knowledge_bases kb").
		Select("kb.id,kb.tenant_id,kb.type,kb.name,kb.embedding_model_id,"+
			"kb.indexing_strategy,kb.indexing_strategy IS NOT NULL AS strategy_present,"+
			"kb.vector_store_id,kb.is_temporary").
		Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
		Where("kb.id=? AND kb.tenant_id=? AND kb.deleted_at IS NULL AND kb.is_temporary=false", kb, tenant).
		Take(&row).Error
	if err != nil {
		return nil, err
	}
	row.PrivateOwnerID, err = types.PrivateKBOwner(r.db.WithContext(ctx), kb)
	if !row.StrategyPresent {
		row.IndexingStrategy = types.DefaultIndexingStrategy()
	}
	if err != nil {
		return nil, err
	}
	if row.PrivateOwnerID != "" && row.PrivateOwnerID != user {
		return nil, access.ErrForbidden
	}
	return &row, nil
}

// LoadWebRetrievalConfig projects allowlisted engine facts under fresh exact target checks.
func (r *EnterpriseAccessRepository) LoadWebRetrievalConfig(ctx context.Context,
	target *access.WebTextTarget,
) (*WebRetrievalConfig, error) {
	if target == nil {
		return nil, access.ErrForbidden
	}
	if err := target.CheckStore(ctx, r); err != nil {
		return nil, err
	}
	d := target.Descriptor()
	row, err := r.webRetrievalConfig(ctx, d.TenantID, d.ID, types.CallerFromContext(ctx).UserID)
	if err != nil {
		return nil, err
	}
	if row.EmbeddingModelID != d.EmbeddingModelID || row.Type != d.Type ||
		d.IndexingStrategy != nil && !reflect.DeepEqual(*d.IndexingStrategy, row.IndexingStrategy) {
		return nil, access.ErrForbidden
	}
	if row.Name != d.Name {
		// Public descriptors have already passed the stricter text sanitizer.
		// A display-name change cannot publish an older admitted descriptor.
		name, err := access.SanitizePortalText(row.Name)
		if err != nil || name != d.Name {
			return nil, access.ErrForbidden
		}
	}
	if err = target.CheckStore(access.WithoutPortalSnapshotReads(ctx), r); err != nil {
		return nil, err
	}
	fresh, err := r.webRetrievalConfig(access.WithoutPortalSnapshotReads(ctx),
		d.TenantID, d.ID, types.CallerFromContext(ctx).UserID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(row, fresh) {
		return nil, access.ErrForbidden
	}
	return row, nil
}

// LoadWebSharedPolicyKB checks recipient membership/share before this metadata-only
// read; repeat it afterwards. No source body or tenant/KB role is issued.
func (r *EnterpriseAccessRepository) LoadWebSharedPolicyKB(ctx context.Context,
	grant *access.WebSharedReadGrant,
) (*types.KnowledgeBase, error) {
	tenant, kb, user, err := grant.PolicyBinding(ctx)
	if err != nil {
		return nil, err
	}
	row, err := r.webRetrievalConfig(ctx, tenant, kb, user)
	if err != nil {
		return nil, err
	}
	if _, _, _, err = grant.PolicyBinding(access.WithoutPortalSnapshotReads(ctx)); err != nil {
		return nil, err
	}
	fresh, err := r.webRetrievalConfig(access.WithoutPortalSnapshotReads(ctx), tenant, kb, user)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(row, fresh) {
		return nil, access.ErrForbidden
	}
	return &types.KnowledgeBase{
		ID: row.ID, TenantID: row.TenantID, Type: row.Type, Name: row.Name,
		PrivateOwnerID: row.PrivateOwnerID, EmbeddingModelID: row.EmbeddingModelID,
		IndexingStrategy: row.IndexingStrategy, VectorStoreID: row.VectorStoreID,
	}, nil
}

// General lookups remain unavailable on the narrow share-policy adapter.
func (r *webSharedPolicyLookup) GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error) {
	return nil, access.ErrForbidden
}

type webSharedPolicyLookup struct{ *EnterpriseAccessRepository }

func (r *webSharedPolicyLookup) CheckWebShareSource(
	ctx context.Context,
	owner uint64,
	kb string,
	recipient uint64,
) error {
	// Intersect the established share evaluator with the live source author's
	// account/membership and the SAME organization/recipient/KB relation. An
	// unrelated live share cannot rescue a revoked share's author or recipient.
	var count int64
	err := r.db.WithContext(ctx).Table("kb_shares s").
		Joins("JOIN knowledge_bases b ON b.id=s.knowledge_base_id AND b.tenant_id=s.source_tenant_id").
		Joins("JOIN tenants owner ON owner.id=b.tenant_id AND owner.status='active' AND owner.deleted_at IS NULL").
		Joins("JOIN organizations org ON org.id=s.organization_id AND org.deleted_at IS NULL").
		Joins("JOIN organization_tenant_members src ON src.organization_id=org.id AND src.tenant_id=b.tenant_id").
		Joins("JOIN organization_tenant_members dst ON dst.organization_id=org.id AND dst.tenant_id=?", recipient).
		Joins("JOIN tenant_members author ON author.user_id=s.shared_by_user_id AND author.tenant_id=b.tenant_id").
		Joins("JOIN users u ON u.id=author.user_id AND u.is_active=true AND u.deleted_at IS NULL").
		Where("b.id=? AND b.tenant_id=? AND b.deleted_at IS NULL "+
			"AND b.is_temporary=false AND s.deleted_at IS NULL", kb, owner).
		Where("author.status='active' AND author.deleted_at IS NULL").
		Where("(author.role IN ('owner','admin') OR (author.role='contributor' AND b.creator_id=author.user_id))").
		Where("s.permission IN ('viewer','editor','admin') AND dst.role IN ('viewer','editor','admin')").
		Count(&count).Error
	if err != nil {
		return err
	}
	if count == 0 {
		return access.ErrForbidden
	}
	return nil
}

func (r *webSharedPolicyLookup) WebPolicyStore() access.DocumentPolicyStore {
	return r.EnterpriseAccessRepository
}

// WebDocumentChunkMatches probes only identity metadata before a client-supplied hit locator can
// reach a body reader. A different document's chunk conveys no authority.
func (r *EnterpriseAccessRepository) WebDocumentChunkMatches(ctx context.Context,
	target *access.WebTextTarget, document, chunk string,
) (bool, error) {
	if err := target.CheckStore(ctx, r); err != nil {
		return false, err
	}
	if err := target.CheckDocumentID(ctx, document); err != nil {
		return false, err
	}
	d := target.Descriptor()
	if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), document, d.ID); err != nil {
		return false, err
	}
	var count int64
	err := r.db.WithContext(ctx).Table("chunks").Where(
		"id=? AND knowledge_id=? AND knowledge_base_id=? AND tenant_id=? AND deleted_at IS NULL",
		chunk, document, d.ID, d.TenantID).Count(&count).Error
	if err != nil {
		return false, err
	}
	if err = target.CheckStore(access.WithoutPortalSnapshotReads(ctx), r); err != nil {
		return false, err
	}
	return count == 1, nil
}

// WebSharedPolicyLookup provides the exact checked shared metadata boundary.
func (r *EnterpriseAccessRepository) WebSharedPolicyLookup() access.WebKnowledgeLookup {
	return &webSharedPolicyLookup{r}
}

type webMemberPolicyLookup struct {
	store      *EnterpriseAccessRepository
	workspaces *access.WebWorkspaceAccess
	tenant     uint64
}

func (r *webMemberPolicyLookup) WebPolicyStore() access.DocumentPolicyStore { return r.store }

// WebMemberPolicyLookup binds canonical metadata to an admitted workspace.
func (r *EnterpriseAccessRepository) WebMemberPolicyLookup(ws *access.WebWorkspaceAccess,
	tenant uint64,
) access.WebKnowledgeLookup {
	return &webMemberPolicyLookup{r, ws, tenant}
}

func (r *webMemberPolicyLookup) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if r.workspaces == nil || !r.workspaces.AllowsTenant(r.tenant) ||
		!r.workspaces.AllowsKnowledgeBaseFilter(id) {
		return nil, access.ErrForbidden
	}
	if err := r.workspaces.Revalidate(ctx); err != nil {
		return nil, err
	}
	row, err := r.store.webRetrievalConfig(ctx, r.tenant, id, r.workspaces.Caller().UserID)
	if err != nil {
		return nil, err
	}
	if err = r.workspaces.Revalidate(access.WithoutPortalSnapshotReads(ctx)); err != nil {
		return nil, err
	}
	fresh, err := r.store.webRetrievalConfig(access.WithoutPortalSnapshotReads(ctx), r.tenant, id,
		r.workspaces.Caller().UserID)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(row, fresh) {
		return nil, access.ErrForbidden
	}
	return &types.KnowledgeBase{
		ID: row.ID, TenantID: row.TenantID, Type: row.Type, Name: row.Name,
		PrivateOwnerID: row.PrivateOwnerID, EmbeddingModelID: row.EmbeddingModelID,
		IndexingStrategy: row.IndexingStrategy, VectorStoreID: row.VectorStoreID,
	}, nil
}
