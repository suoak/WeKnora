package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// AssetResourceAccessLoader adapts live application identities, memberships,
// shares, Personal Key scopes and source/document policies. It owns no ACL DB.
type AssetResourceAccessLoader struct {
	db       *gorm.DB
	keys     interfaces.TenantAPIKeyRepository
	shares   interfaces.KBShareService
	agents   interfaces.AgentShareService
	document *DocumentReadPolicy
	portal   *PortalMCPKnowledge
}

// NewAssetResourceAccessLoader loads current production authority without restoring historical grants.
func NewAssetResourceAccessLoader(db *gorm.DB, keys interfaces.TenantAPIKeyRepository,
	shares interfaces.KBShareService, agents interfaces.AgentShareService,
	document *DocumentReadPolicy, portal *PortalMCPKnowledge,
) *AssetResourceAccessLoader {
	return &AssetResourceAccessLoader{
		db: db, keys: keys, shares: shares,
		agents: agents, document: document, portal: portal,
	}
}

type assetAccessDocument struct {
	ID, KnowledgeBaseID, FileHash, ParseStatus, EnableStatus, EmbeddingModelID, Metadata string
	TenantID                                                                             uint64
	UpdatedAt                                                                            time.Time
	DeletedAt                                                                            *time.Time
	AssetState                                                                           assetlifecycle.State
	AssetVersion                                                                         int64
	AssetCause                                                                           assetlifecycle.Cause
}

type assetAccessKB struct {
	ID, PrivateOwnerID, EmbeddingModelID string
	CreatorID                            string
	Type                                 string
	TenantID                             uint64
	IsTemporary                          bool
	UpdatedAt                            time.Time
	DeletedAt                            *time.Time
}

// personalKBContainerRestoreKey carries the server-created proof for the
// dedicated personal knowledge-base restore operation. It is never decoded
// from HTTP input and only permits the exact retained KB/tenant/owner.
type personalKBContainerRestoreKey struct{}

type personalKBContainerRestoreProof struct {
	TenantID uint64
	KBID     string
	OwnerID  string
	RecordID string
}

func (p *personalKBContainerRestoreProof) matches(tenant uint64, kb string) bool {
	return p != nil && p.TenantID != 0 && p.TenantID == tenant &&
		p.KBID != "" && p.KBID == kb && p.OwnerID != "" && p.RecordID != ""
}

type assetAccessIdentity struct {
	ID            string
	IsActive      bool
	IsSystemAdmin bool
	UpdatedAt     time.Time
}

// LoadResourceAccessBatch never reads title/body/file URLs for authorization.
// Every call starts a fresh policy phase, including grant revalidation.
func (l *AssetResourceAccessLoader) LoadResourceAccessBatch(ctx context.Context,
	op types.ResourceOperation, refs []access.ResourceRef,
) (*access.ResourceAccessBatch, error) {
	if l == nil || l.db == nil || !op.Valid() || op == types.ResourcePurge || len(refs) == 0 ||
		len(refs) > access.MaxResourceAuthorizationBatch {
		return nil, access.ErrForbidden
	}
	caller := types.CallerFromContext(ctx)
	if proof, ok := ctx.Value(assetSourceMaintenanceKey{}).(*assetSourceMaintenance); ok {
		return l.loadSourceMaintenance(ctx, op, refs, proof)
	}
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID != caller.UserID ||
		principal.ID == "" || types.IsSyntheticUserID(principal.ID) {
		return nil, access.ErrUnauthorized
	}
	// Preserve cancellation/identity, discard previous read authority caches and
	// keep operation preflight reads out of the eventual HTTP body-read ledger.
	fresh := types.WithPrivateKBOwnerReadFactLoader(types.WithLegacyReadScope(ctx), nil)
	fresh = access.WithoutPortalReadFactReuse(access.WithoutPortalSnapshotReads(fresh))
	db := l.db.WithContext(fresh)
	var identity assetAccessIdentity
	if err := db.Table("users").Select("id,is_active,is_system_admin,updated_at").
		Where("id=? AND deleted_at IS NULL", principal.ID).Take(&identity).Error; err != nil {
		return nil, err
	}
	if !identity.IsActive {
		return nil, access.ErrUnauthorized
	}
	var member types.TenantMember
	err := db.Table("tenant_members").Where("user_id=? AND tenant_id=? AND deleted_at IS NULL",
		principal.ID, caller.TenantID).Take(&member).Error
	memberActive := err == nil && member.Status == types.TenantMemberStatusActive && member.Role.IsValid()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	liveCaller := caller
	if memberActive {
		liveCaller.Role = member.Role
	} else {
		liveCaller.Role = types.TenantRoleViewer
	}
	fresh = types.WithCaller(fresh, liveCaller)
	keyVersion, keyCtx, err := l.liveAssetCredential(fresh, op)
	if err != nil {
		return nil, err
	}
	batch, err := l.loadFacts(keyCtx, op, refs, liveCaller, member, memberActive, identity, keyVersion)
	if err != nil {
		return nil, err
	}
	batch.Caller = caller
	batch.Principal = principal
	return batch, nil
}

// loadFacts composes the live KB/share/agent/portal/source/document policy for
// one already-authenticated subject. It is shared by the request entry point
// and by persisted-capability revalidation so both observe the same decisions.
func (l *AssetResourceAccessLoader) loadFacts(
	fresh context.Context,
	op types.ResourceOperation,
	refs []access.ResourceRef,
	liveCaller types.Caller,
	member types.TenantMember,
	memberActive bool,
	identity assetAccessIdentity,
	keyVersion int64,
) (*access.ResourceAccessBatch, error) {
	db := l.db.WithContext(fresh)
	ids, kbIDs := make([]string, 0, len(refs)), make([]string, 0, len(refs))
	for _, ref := range refs {
		ids, kbIDs = append(ids, ref.KnowledgeID), append(kbIDs, ref.KBID)
	}
	var documents []assetAccessDocument
	if err := db.Raw(`SELECT k.id,k.tenant_id,k.knowledge_base_id,k.updated_at,k.file_hash,
k.parse_status,k.enable_status,k.embedding_model_id,k.metadata,k.deleted_at,
COALESCE(a.state,'active') AS asset_state,COALESCE(a.version,0) AS asset_version,
COALESCE((SELECT e.cause FROM knowledge_asset_events e WHERE e.tenant_id=k.tenant_id
AND e.knowledge_id=k.id ORDER BY e.to_version DESC LIMIT 1),'') AS asset_cause
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id IN ?`, ids).Scan(&documents).Error; err != nil {
		return nil, err
	}
	if len(documents) != len(refs) {
		return nil, access.ErrForbidden
	}
	restoreProof, _ := fresh.Value(personalKBContainerRestoreKey{}).(*personalKBContainerRestoreProof)
	var kbRows []assetAccessKB
	kbQuery := `SELECT kb.id,kb.tenant_id,kb.embedding_model_id,kb.type,kb.is_temporary,kb.updated_at,kb.deleted_at,
COALESCE(kb.creator_id,'') AS creator_id,
COALESCE(p.owner_id,'') AS private_owner_id FROM knowledge_bases kb
JOIN tenants t ON t.id=kb.tenant_id AND t.status='active' AND t.deleted_at IS NULL
LEFT JOIN feishu_private_kbs p ON p.kb_id=kb.id WHERE kb.id IN ?`
	if op != types.ResourceRestore || restoreProof == nil {
		kbQuery += ` AND kb.deleted_at IS NULL`
	}
	if err := db.Raw(kbQuery, kbIDs).Scan(&kbRows).Error; err != nil {
		return nil, err
	}
	kbs := make(map[string]assetAccessKB, len(kbRows))
	for _, kb := range kbRows {
		kbs[kb.ID] = kb
	}
	byID := make(map[string]assetAccessDocument, len(documents))
	for _, doc := range documents {
		byID[doc.ID] = doc
	}
	// These are existing live authorization facts, not new policy tables.
	var sources []struct {
		ID, KnowledgeBaseID, LegacyAccessState string
		UpdatedAt                              time.Time
		DeletedAt                              *time.Time
	}
	if err := db.Table("data_sources").Select("id,knowledge_base_id,legacy_access_state,deleted_at").
		Where("knowledge_base_id IN ?", kbIDs).Order("id").Find(&sources).Error; err != nil {
		return nil, err
	}
	var legacy []struct {
		ID, KnowledgeID, State, SourceRevision string
		Generation                             int64
		UpdatedAt                              time.Time
	}
	if err := db.Table("feishu_legacy_resources").
		Select("id,knowledge_id,state,source_revision,generation,updated_at").
		Where("knowledge_id IN ?", ids).Order("id").Find(&legacy).Error; err != nil {
		return nil, err
	}
	var shares []struct {
		ID, OrganizationID, KnowledgeBaseID, Permission string
		UpdatedAt                                       time.Time
		DeletedAt                                       *time.Time
	}
	if err := db.Table("kb_shares").Select("id,organization_id,knowledge_base_id,permission,updated_at,deleted_at").
		Where("knowledge_base_id IN ?", kbIDs).Order("id").Find(&shares).Error; err != nil {
		return nil, err
	}
	portalDocuments := map[string]bool{}
	manifestTargets := map[string]*access.PortalKBTarget{}
	_, keyed := types.TenantAPIKeyScopeFromContext(fresh)
	if assetReadOperation(op) && op != types.ResourceDownload && keyed && l.portal != nil && l.portal.Resolver != nil {
		if targets, resolveErr := l.portal.Resolver.Resolve(fresh, kbIDs); resolveErr == nil {
			for _, target := range targets {
				if grant := target.ManifestGrant(); grant != nil {
					pool, err := db.DB()
					if err != nil || !grant.AuthorizesSQLPool(pool) {
						return nil, access.ErrForbidden
					}
					manifestTargets[target.Descriptor().ID] = target
					continue
				}
				if err := target.Revalidate(fresh); err != nil {
					return nil, err
				}
				for _, id := range target.DocumentIDs() {
					portalDocuments[id] = true
				}
			}
		}
	}
	batch := &access.ResourceAccessBatch{}
	for _, ref := range refs {
		doc, found := byID[ref.KnowledgeID]
		kb, kbFound := kbs[ref.KBID]
		if !found || !kbFound || doc.TenantID != ref.TenantID || doc.KnowledgeBaseID != ref.KBID ||
			kb.TenantID != ref.TenantID || kb.IsTemporary || (doc.DeletedAt != nil && doc.AssetVersion == 0) {
			return nil, access.ErrForbidden
		}
		if kb.DeletedAt != nil {
			if op != types.ResourceRestore || !restoreProof.matches(kb.TenantID, kb.ID) {
				return nil, access.ErrForbidden
			}
		}
		if ref.OrganizationID != "" {
			var count int64
			if err := db.Table("organization_tenant_members").Where("organization_id=? AND tenant_id=?",
				ref.OrganizationID, ref.TenantID).Count(&count).Error; err != nil || count != 1 {
				return nil, access.ErrForbidden
			}
		}
		parent := &types.KnowledgeBase{
			ID: kb.ID, Type: kb.Type, TenantID: kb.TenantID,
			CreatorID: kb.CreatorID, PrivateOwnerID: kb.PrivateOwnerID,
		}
		required := types.OrgRoleEditor
		// Match the existing original-file route: download requires Editor,
		// whereas parsed-content reading permits Viewer.
		if assetReadOperation(op) && op != types.ResourceDownload {
			required = types.OrgRoleViewer
		}
		resolved, resolveErr := access.ResolveKB(fresh, access.KBRequest{Caller: liveCaller}, parent,
			required, l.shares, l.agents)
		baseAllowed := memberActive && resolveErr == nil
		if (!assetReadOperation(op) || op == types.ResourceDownload) &&
			kb.TenantID == liveCaller.TenantID {
			baseAllowed = baseAllowed && member.Role.HasPermission(types.TenantRoleContributor)
		}
		if resolved != nil && !assetReadOperation(op) {
			writeCtx := resolved.Context(fresh)
			keyScope, keyed := types.TenantAPIKeyScopeFromContext(fresh)
			switch {
			case (op == types.ResourceTrash || op == types.ResourceInspectAsset) &&
				keyed && keyScope.ScopeType == types.APIKeyScopeUserMCP:
				// A personal delete_content grant replaces the content-write
				// ingest capability check; deletion never derives from
				// ingest/add_content/full_access and cannot edit content.
				// Live key scope, membership, share, owner and same-workspace
				// checks still apply; cross-tenant shares never authorize delete.
				baseAllowed = baseAllowed && kb.TenantID == liveCaller.TenantID &&
					access.CheckKBContentCreate(writeCtx, parent, l.shares) == nil &&
					access.RequireKBDeleteContentWrite(writeCtx, parent) == nil
			default:
				baseAllowed = baseAllowed && access.RequireKBWrite(writeCtx, parent) == nil
			}
		}
		if op == types.ResourceInspectAsset || op == types.ResourceRestore {
			// Governance can restore the same retained asset in place without
			// obtaining a read/download grant. Source and document policies
			// below still apply; no historical audience is restored. A keyed
			// credential never elevates through the actor's web role: its live
			// capability, KB scope and owner grant remain binding.
			_, keyed := types.TenantAPIKeyScopeFromContext(fresh)
			if !keyed {
				baseAllowed = identity.IsSystemAdmin || (memberActive && liveCaller.TenantID == ref.TenantID &&
					member.Role.HasPermission(types.TenantRoleAdmin)) || baseAllowed
			}
		}
		baseAllowed = baseAllowed || (assetReadOperation(op) && portalDocuments[doc.ID])
		sourceAllowed := true
		if op != types.ResourceTrash && op != types.ResourceInspectAsset {
			sourceAllowed = types.CheckKnowledgeSourceAuthority(db, doc.ID, ref.KBID) == nil
		}
		if op == types.ResourceRestore && (doc.AssetCause == assetlifecycle.SourceDeleted ||
			doc.AssetCause == assetlifecycle.SourceRevoked) {
			// A retained source tombstone is not evidence of renewed external
			// authorization. Only a future verified source recovery can release it.
			sourceAllowed = false
		}
		documentAllowed := true
		if l.document != nil && l.document.enabled && op != types.ResourceInspectAsset {
			documentAllowed = false
			if l.document.reader != nil && doc.AssetState == assetlifecycle.Active {
				readOp := types.DocumentRead
				if mapped, ok := op.DocumentReadOperation(); ok {
					readOp = mapped
				}
				_, err := l.document.reader.Authorize(fresh, kb.ID, doc.ID, readOp)
				documentAllowed = err == nil
			}
		}
		mode := "inherit"
		if l.document != nil && l.document.enabled {
			mode = "restrict"
		}
		var protection struct {
			Version       int64
			CoreProtected bool
			Settings      string
		}
		if err := db.Table("knowledge_asset_policies").Where("tenant_id=? AND knowledge_base_id=?",
			ref.TenantID, ref.KBID).Take(&protection).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		batch.Facts = append(batch.Facts, access.ResourceAccessFacts{
			ResourceRef: ref, ACLMode: mode, BoundaryAllowed: true, BaseAllowed: baseAllowed,
			DocumentAllowed: documentAllowed, SourceAllowed: sourceAllowed, ProtectionAllowed: true,
			Lifecycle: doc.AssetState, RetrievalEnabled: doc.EnableStatus == "enabled",
			ValidUntil: time.Now().UTC().Add(30 * time.Second),
			Versions: access.ResourceAccessVersions{
				Identity: assetFactVersion(identity), Credential: keyVersion, Membership: assetFactVersion(member),
				ACL:       assetFactVersion([]any{kb, shares}),
				Source:    assetFactVersion([]any{doc.Metadata, sources, legacy}),
				Lifecycle: doc.AssetVersion, Protection: assetFactVersion(protection),
				Content: assetFactDigest([]any{doc.UpdatedAt, doc.FileHash, doc.EmbeddingModelID, kb.EmbeddingModelID}),
			},
		})
	}
	// Only persisted, tuple-checked references can enter the manifest path.
	// Leave independent source, lifecycle and restrictive document ACL facts
	// intact. Require repeats this phase and compares the original fence.
	for kb, target := range manifestTargets {
		var selected []access.ResourceRef
		for _, fact := range batch.Facts {
			if fact.KBID == kb {
				selected = append(selected, fact.ResourceRef)
			}
		}
		if err := target.Revalidate(fresh); err != nil {
			return nil, err
		}
		fence, err := target.ManifestGrant().CheckAssetReads(fresh, op, selected)
		if err != nil {
			return nil, err
		}
		for i := range batch.Facts {
			fact := &batch.Facts[i]
			if fact.KBID == kb {
				fact.BaseAllowed = true
				// The manifest binds the live credential, scopes and epochs.
				// The legacy key version includes updated_at on usage touches.
				fact.Versions.Credential = assetFactVersion(fence)
			}
		}
	}
	return batch, nil
}

func assetReadOperation(op types.ResourceOperation) bool {
	return op == types.ResourceRead || op == types.ResourceRetrieve || op == types.ResourceDownload
}

func assetFactDigest(value any) string {
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func assetFactVersion(value any) int64 {
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(encoded)
	return int64(binary.BigEndian.Uint64(digest[:8]) & uint64(0x7fffffffffffffff))
}

func (l *AssetResourceAccessLoader) liveAssetCredential(ctx context.Context,
	op types.ResourceOperation,
) (int64, context.Context, error) {
	scope, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if !keyed {
		return 0, ctx, nil
	}
	return l.liveCredentialFor(ctx, op, scope, types.CallerFromContext(ctx).UserID,
		types.CallerFromContext(ctx).TenantID)
}

// liveCredentialFor re-reads the credential row for a known key id. Callers
// either project the request's keyed scope (request path) or a persisted
// issuance credential (redemption); both observe the same live row. The
// expected owner and execution tenant come from the caller being authorized,
// never from the request alone.
func (l *AssetResourceAccessLoader) liveCredentialFor(ctx context.Context,
	op types.ResourceOperation, scope types.TenantAPIKeyScope, ownerUserID string, tenantID uint64,
) (int64, context.Context, error) {
	var key struct {
		ID                             uint64
		OwnerUserID                    *string
		ScopeType                      types.APIKeyScopeType
		Capabilities, KnowledgeBaseIDs string
		FullAccess                     bool
		RevokedAt, ExpiresAt           *time.Time
		UpdatedAt                      time.Time
	}
	if err := l.db.WithContext(ctx).Table("tenant_api_keys").Select(
		"id,owner_user_id,scope_type,capabilities,knowledge_base_ids,full_access,revoked_at,expires_at,updated_at").
		Where("id=?", scope.KeyID).Take(&key).Error; err != nil {
		return 0, ctx, err
	}
	if key.ScopeType != types.APIKeyScopeUserMCP || key.OwnerUserID == nil ||
		*key.OwnerUserID != ownerUserID || key.RevokedAt != nil ||
		key.ExpiresAt != nil && !time.Now().Before(*key.ExpiresAt) {
		return 0, ctx, access.ErrUnauthorized
	}
	live := scope
	live.FullAccess = key.FullAccess
	if err := json.Unmarshal([]byte(key.Capabilities), &live.Capabilities); err != nil {
		return 0, ctx, err
	}
	capability := types.APIKeyCapabilityIngest
	switch op {
	case types.ResourceTrash, types.ResourceInspectAsset:
		capability = types.APIKeyCapabilityDeleteContent
	case types.ResourceRead, types.ResourceRetrieve, types.ResourceDownload:
		capability = types.APIKeyCapabilityRetrieve
	}
	if !live.HasCapability(capability) || !scope.HasCapability(capability) {
		return 0, ctx, access.ErrForbidden
	}
	if tenantID == 0 {
		if op != types.ResourceRead && op != types.ResourceRetrieve {
			return 0, ctx, access.ErrForbidden
		}
		// The existing Portal resolver verifies each target's live user-key
		// scope independently. A global read has no selected execution tenant;
		// it cannot borrow a synthetic tenant-zero scope or mutation authority.
		return assetFactVersion(key), types.WithTenantAPIKeyScope(ctx, live), nil
	}
	lookup, ok := l.keys.(interfaces.UserMCPAPIKeyRepository)
	if !ok {
		return 0, ctx, access.ErrForbidden
	}
	current, err := lookup.GetUserMCPTenantScope(ctx, key.ID, tenantID)
	if err != nil || current == nil {
		return 0, ctx, access.ErrForbidden
	}
	live.KnowledgeBaseRestricted = current.KBScopeMode == types.APIKeyKBScopeSelected
	live.KnowledgeBaseIDs = types.StringArray{}
	for _, kb := range current.KnowledgeBases {
		live.KnowledgeBaseIDs = append(live.KnowledgeBaseIDs, kb.KnowledgeBaseID)
	}
	return assetFactVersion([]any{key, current}), types.WithTenantAPIKeyScope(ctx, live), nil
}
