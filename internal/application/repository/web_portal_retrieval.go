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

// The grant has checked recipient membership/share before this metadata-only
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
	return &types.KnowledgeBase{ID: row.ID, TenantID: row.TenantID, Type: row.Type, Name: row.Name,
		PrivateOwnerID: row.PrivateOwnerID, EmbeddingModelID: row.EmbeddingModelID,
		IndexingStrategy: row.IndexingStrategy, VectorStoreID: row.VectorStoreID}, nil
}

// General lookups remain unavailable on the narrow share-policy adapter.
func (r *webSharedPolicyLookup) GetKnowledgeBaseByIDOnly(context.Context, string) (*types.KnowledgeBase, error) {
	return nil, access.ErrForbidden
}

type webSharedPolicyLookup struct{ *EnterpriseAccessRepository }

func (r *webSharedPolicyLookup) WebPolicyStore() access.DocumentPolicyStore {
	return r.EnterpriseAccessRepository
}

// Only identity metadata is probed before a client-supplied hit locator can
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

func (r *EnterpriseAccessRepository) WebSharedPolicyLookup() access.WebKnowledgeLookup {
	return &webSharedPolicyLookup{r}
}

type webMemberPolicyLookup struct {
	store      *EnterpriseAccessRepository
	workspaces *access.WebWorkspaceAccess
	tenant     uint64
}

func (r *webMemberPolicyLookup) WebPolicyStore() access.DocumentPolicyStore { return r.store }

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
	return &types.KnowledgeBase{ID: row.ID, TenantID: row.TenantID, Type: row.Type, Name: row.Name,
		PrivateOwnerID: row.PrivateOwnerID, EmbeddingModelID: row.EmbeddingModelID,
		IndexingStrategy: row.IndexingStrategy, VectorStoreID: row.VectorStoreID}, nil
}
