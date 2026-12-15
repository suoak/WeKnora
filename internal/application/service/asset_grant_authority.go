package service

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// IssueGrantAuthority derives the server-owned issuance evidence for one stored
// resource from the authenticated caller and the live policies that let that
// caller read the bytes. It never reads identity from the request body and never
// falls back to a shared or synthetic identity: an unattributable request is
// denied, so the catalog refuses to mint a capability row for it.
//
// The result pins the exact owner binding, tenant, document/KB, content version
// and credential that justified the read. Redemption replays those parts against
// current state; the token itself proves nothing.
func (l *AssetResourceAccessLoader) IssueGrantAuthority(
	ctx context.Context, resource *types.StoredResource,
) (access.GrantAuthority, error) {
	var empty access.GrantAuthority
	if l == nil || l.db == nil || resource == nil || resource.ID == "" || resource.TenantID == 0 ||
		resource.State != types.ResourceStateActive {
		return empty, access.ErrForbidden
	}
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || !principal.Valid() {
		return empty, access.ErrUnauthorized
	}
	caller := types.CallerFromContext(ctx)
	if caller.TenantID == 0 {
		return empty, access.ErrUnauthorized
	}

	// A fresh policy phase: no cached portal snapshot and no legacy read scope
	// carried over from the caller's earlier work.
	fresh := types.WithPrivateKBOwnerReadFactLoader(types.WithLegacyReadScope(ctx), nil)
	fresh = access.WithoutPortalReadFactReuse(access.WithoutPortalSnapshotReads(fresh))
	db := l.db.WithContext(fresh)
	if err := requireActiveGrantTenants(db, caller.TenantID, resource.TenantID); err != nil {
		return empty, err
	}

	if principal.Type == types.PrincipalSystemTask {
		return l.issueSystemTaskAuthority(fresh, db, resource, principal, caller)
	}

	bindings, err := loadResourceOwnerBindings(db, resource)
	if err != nil {
		return empty, err
	}
	scope, keyed := types.TenantAPIKeyScopeFromContext(ctx)

	switch principal.Type {
	case types.PrincipalWebUser:
		if principal.ID != caller.UserID || types.IsSyntheticUserID(principal.ID) {
			return empty, access.ErrUnauthorized
		}
		return l.issueWebAuthority(fresh, db, resource, bindings, principal, caller, scope, keyed)
	case types.PrincipalIMUser, types.PrincipalMCPEndpoint, types.PrincipalAPITenant,
		types.PrincipalAPIExternalUser, types.PrincipalEmbedSession, types.PrincipalEmbedVisitor:
		// Machine principals are authorized by their own live record and the
		// exact owner binding, never by a borrowed human membership.
		return l.issueMachineAuthority(fresh, db, resource, bindings, principal, caller, scope, keyed)
	default:
		return empty, access.ErrForbidden
	}
}

// issueSystemTaskAuthority gives a worker rendering (an admitted task's report
// download) narrowly scoped provenance. The proof is the task grant the worker
// itself installed with access.WithKBTaskWrite, never a request value; it must
// name the resource's workspace and knowledge base. Only an unbound temporary
// object qualifies, and the row is keyed to that exact object, so a worker can
// never obtain capability on a document, message or persistent asset.
func (l *AssetResourceAccessLoader) issueSystemTaskAuthority(
	fresh context.Context, db *gorm.DB, resource *types.StoredResource,
	principal types.Principal, caller types.Caller,
) (access.GrantAuthority, error) {
	var empty access.GrantAuthority
	kbID, tenantID, ok := access.TaskKBGrant(fresh)
	if !ok || tenantID != resource.TenantID || tenantID != caller.TenantID || kbID == "" ||
		principal.ID != tenantIDString(tenantID)+":"+kbID {
		return empty, access.ErrForbidden
	}
	if resource.Lifecycle != types.ResourceLifecycleTemporary || resource.State != types.ResourceStateActive ||
		resource.ContentHash == "" {
		return empty, access.ErrForbidden
	}
	var bound int64
	if err := db.Table("resource_bindings").Where("resource_id=?", resource.ID).Count(&bound).Error; err != nil {
		return empty, err
	}
	// A temporary object that gained an owner is no longer a worker rendering;
	// it must be read through that owner's own policy.
	if bound != 0 {
		return empty, access.ErrForbidden
	}
	live, err := knowledgeBaseLive(db, kbID, tenantID)
	if err != nil {
		return empty, err
	}
	if !live {
		return empty, access.ErrForbidden
	}
	return access.GrantAuthority{
		PrincipalType: principal.Type, PrincipalID: principal.ID,
		TenantID: tenantID, OwnerType: types.ResourceOwnerSystemTask, OwnerID: resource.ID,
		KnowledgeBaseID: kbID, ContentHash: resource.ContentHash, Operation: types.ResourceRead,
	}, nil
}

func tenantIDString(tenantID uint64) string {
	return strconv.FormatUint(tenantID, 10)
}

func knowledgeBaseLive(db *gorm.DB, kbID string, tenantID uint64) (bool, error) {
	if kbID == "" || tenantID == 0 {
		return false, nil
	}
	var live int64
	err := db.Table("knowledge_bases kb").
		Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
		Where("kb.id=? AND kb.tenant_id=? AND kb.deleted_at IS NULL", kbID, tenantID).
		Count(&live).Error
	return live == 1, err
}

// resourceOwnerBindings lists the durable claims on a resource, deterministically
// ordered so issuance and redemption agree on which binding was used.
type resourceOwnerBinding struct {
	OwnerType string
	OwnerID   string
	Relation  string
}

func loadResourceOwnerBindings(db *gorm.DB, resource *types.StoredResource) ([]resourceOwnerBinding, error) {
	var bindings []resourceOwnerBinding
	if err := db.Table("resource_bindings").Select("owner_type,owner_id,relation").
		Where("resource_id=? AND tenant_id=?", resource.ID, resource.TenantID).
		Order("owner_type,owner_id").Find(&bindings).Error; err != nil {
		return nil, err
	}
	// A resource always carries at least one owner; an unbound object has no
	// attributable origin.
	if len(bindings) == 0 {
		return nil, access.ErrForbidden
	}
	return bindings, nil
}

// issueWebAuthority composes the human identity chain for issuance: account
// active, tenant membership live, Personal MCP key still owned by that user, then
// the ordinary KB share / source / document composition for the exact binding.
func (l *AssetResourceAccessLoader) issueWebAuthority(
	fresh context.Context, db *gorm.DB, resource *types.StoredResource,
	bindings []resourceOwnerBinding, principal types.Principal, caller types.Caller,
	scope types.TenantAPIKeyScope, keyed bool,
) (access.GrantAuthority, error) {
	var empty access.GrantAuthority
	var identity assetAccessIdentity
	if err := db.Table("users").Select("id,is_active,is_system_admin,updated_at").
		Where("id=? AND deleted_at IS NULL", principal.ID).Take(&identity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return empty, access.ErrForbidden
		}
		return empty, err
	}
	if !identity.IsActive {
		return empty, access.ErrUnauthorized
	}
	var member types.TenantMember
	err := db.Table("tenant_members").Where("user_id=? AND tenant_id=? AND deleted_at IS NULL",
		principal.ID, caller.TenantID).Take(&member).Error
	memberActive := err == nil && member.Status == types.TenantMemberStatusActive && member.Role.IsValid()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return empty, err
	}
	liveCaller := caller
	if memberActive {
		liveCaller.Role = member.Role
	} else {
		liveCaller.Role = types.TenantRoleViewer
	}
	fresh = withWebGrantIdentity(fresh, principal.ID, caller.TenantID, liveCaller.Role)
	db = l.db.WithContext(fresh)
	credentialKeyID := uint64(0)
	if keyed {
		credentialKeyID = scope.KeyID
	}

	sorted := append([]resourceOwnerBinding(nil), bindings...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].OwnerType != sorted[j].OwnerType {
			return sorted[i].OwnerType < sorted[j].OwnerType
		}
		return sorted[i].OwnerID < sorted[j].OwnerID
	})
	for _, binding := range sorted {
		op := grantBindingOperation(bindings, binding)
		keyVersion, keyCtx, err := l.liveAssetCredential(fresh, op)
		if err != nil {
			continue
		}
		switch binding.OwnerType {
		case types.ResourceOwnerKnowledge:
			kbID, ok := knowledgeBaseOf(db, resource.TenantID, binding.OwnerID)
			if !ok {
				continue
			}
			ref := access.ResourceRef{TenantID: resource.TenantID, KBID: kbID, KnowledgeID: binding.OwnerID}
			batch, loadErr := l.loadFacts(keyCtx, op, []access.ResourceRef{ref}, liveCaller, member,
				memberActive, identity, keyVersion)
			if loadErr != nil || batch == nil || len(batch.Facts) != 1 {
				continue
			}
			fact := batch.Facts[0]
			if fact.Versions.Content == "" {
				continue
			}
			if !access.ResourceOperationAllowed(op, fact, nowUTC()) {
				continue
			}
			return access.GrantAuthority{
				PrincipalType: principal.Type, PrincipalID: principal.ID, UserID: caller.UserID,
				TenantID: caller.TenantID, CredentialKeyID: credentialKeyID,
				OwnerType: binding.OwnerType, OwnerID: binding.OwnerID,
				KnowledgeBaseID: kbID, KnowledgeID: binding.OwnerID,
				DocumentVersion: fact.Versions.Lifecycle, ContentHash: fact.Versions.Content,
				Operation: op,
			}, nil
		case types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument:
			grant := &types.ResourceAccessGrant{
				IssuerPrincipalType: principal.Type, IssuerPrincipalID: principal.ID,
				IssuerUserID: caller.UserID, IssuerTenantID: caller.TenantID,
				OwnerType: binding.OwnerType, OwnerID: binding.OwnerID,
			}
			// Owner rows live under the resource tenant, which can differ from the
			// caller's workspace when an object is shared.
			if resource.ContentHash == "" || !webGrantOwnerAllowed(keyCtx, db, resource, grant, memberActive) ||
				denyIfReferenceDetached(db, resource, grant) != nil {
				continue
			}
			return access.GrantAuthority{
				PrincipalType: principal.Type, PrincipalID: principal.ID, UserID: caller.UserID,
				TenantID: caller.TenantID, CredentialKeyID: credentialKeyID,
				OwnerType: binding.OwnerType, OwnerID: binding.OwnerID,
				ContentHash: resource.ContentHash, Operation: op,
			}, nil
		}
	}
	return empty, access.ErrForbidden
}

// issueMachineAuthority applies the machine principal policy for issuance: the
// live record plus the exact durable owner binding. Knowledge-bound machine
// reads also pin the document content version so a republished document
// invalidates old links.
func (l *AssetResourceAccessLoader) issueMachineAuthority(
	fresh context.Context, db *gorm.DB, resource *types.StoredResource,
	bindings []resourceOwnerBinding, principal types.Principal, caller types.Caller,
	scope types.TenantAPIKeyScope, keyed bool,
) (access.GrantAuthority, error) {
	var empty access.GrantAuthority
	credentialKeyID := uint64(0)
	if keyed && (principal.Type == types.PrincipalAPITenant || principal.Type == types.PrincipalAPIExternalUser ||
		principal.Type == types.PrincipalMCPEndpoint || scope.ScopeType == types.APIKeyScopeUserMCP) {
		credentialKeyID = scope.KeyID
	}
	if scope.KeyID != 0 && credentialKeyID == 0 &&
		(principal.Type == types.PrincipalAPITenant || principal.Type == types.PrincipalAPIExternalUser) {
		return empty, access.ErrForbidden
	}
	// API middleware can attach an incidental real workspace user as well as
	// a synthetic compatibility account. Neither is the machine's authority.
	issuerUserID := ""
	var sourceDenial error
	sorted := append([]resourceOwnerBinding(nil), bindings...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].OwnerType != sorted[j].OwnerType {
			return sorted[i].OwnerType < sorted[j].OwnerType
		}
		return sorted[i].OwnerID < sorted[j].OwnerID
	})
	for _, binding := range sorted {
		if err := fresh.Err(); err != nil {
			return empty, err
		}
		// A source denial can only be superseded by an independently admitted
		// knowledge origin. Chat ownership cannot prove those bytes readable.
		if sourceDenial != nil && binding.OwnerType != types.ResourceOwnerKnowledge {
			continue
		}
		op := grantBindingOperation(bindings, binding)
		// Machine download policy is a separate live authorization decision;
		// an existing body-read allowlist cannot grant original-file download.
		if op == types.ResourceDownload && principal.Type != types.PrincipalAPITenant &&
			principal.Type != types.PrincipalAPIExternalUser {
			continue
		}
		grant := &types.ResourceAccessGrant{
			ResourceID: resource.ID, ContentHash: resource.ContentHash,
			Operation:           string(op),
			IssuerPrincipalType: principal.Type, IssuerPrincipalID: principal.ID,
			IssuerUserID: issuerUserID, IssuerTenantID: caller.TenantID,
			CredentialKeyID: credentialKeyID,
			OwnerType:       binding.OwnerType, OwnerID: binding.OwnerID,
		}
		machineCtx := fresh
		if externalMachineGrant(grant) {
			live, _, err := l.liveMachineContext(fresh, grant)
			if err != nil {
				return empty, err
			}
			machineCtx = live
			grant.ContentHash = machineCredentialContentHash(live, grant, resource.ContentHash)
		} else if !l.liveMachineIssuer(db, grant) {
			if tenantAPIGrant(grant) {
				// A different owner may independently authorize these same bytes
				// (for example a chat-only key's own message). Do not let the
				// first knowledge binding veto every later owner.
				continue
			}
			return empty, access.ErrForbidden
		}
		if binding.OwnerType == types.ResourceOwnerKnowledge {
			kbID, err := knowledgeBaseForGrant(db, resource.TenantID, binding.OwnerID)
			if err != nil {
				if knowledgeOwnerSourceDenied(err) {
					if sourceDenial == nil {
						sourceDenial = err
					}
					continue
				}
				if errors.Is(err, access.ErrForbidden) {
					continue
				}
				return empty, err
			}
			grant.ResourceID = resource.ID
			grant.KnowledgeBaseID = kbID
			grant.KnowledgeID = binding.OwnerID
			// Pin the content evidence first: the readability check below is the
			// same function redemption runs, so it must see the exact hash/version
			// the issued row will carry. Computing it afterwards would deny every
			// issuance because an unpinned row is unreadable by definition.
			contentHash, version, err := machineGrantContentEvidence(db, resource, binding.OwnerID)
			if err != nil {
				if errors.Is(err, access.ErrForbidden) {
					continue
				}
				return empty, err
			}
			if externalMachineGrant(grant) {
				currentHash, err := currentMachineContentHash(db, resource.TenantID, binding.OwnerID, contentHash)
				if err != nil {
					return empty, err
				}
				contentHash = machineCredentialContentHash(machineCtx, grant, currentHash)
			}
			grant.ContentHash = contentHash
			grant.DocumentVersion = version
			// The issuer's own live allowlist and, for a shared knowledge base,
			// the live organization share must still admit this document. The
			// request path checked them once; redemption re-derives them from the
			// persisted row, so issuance records only what already passes.
			if externalMachineGrant(grant) {
				if _, err := l.machineGrantPolicy(fresh, grant, resource); err != nil {
					if knowledgeOwnerSourceDenied(err) {
						if sourceDenial == nil {
							sourceDenial = err
						}
						continue
					}
					if errors.Is(err, access.ErrForbidden) {
						continue
					}
					return empty, err
				}
			} else {
				if !l.machineIssuerReachesKnowledgeBase(fresh, db, grant) {
					continue
				}
				if err := l.denyIfResourceNotReadable(db, grant); err != nil {
					continue
				}
			}
			return access.GrantAuthority{
				PrincipalType: principal.Type, PrincipalID: principal.ID, UserID: issuerUserID,
				TenantID: caller.TenantID, CredentialKeyID: credentialKeyID,
				OwnerType: binding.OwnerType, OwnerID: binding.OwnerID,
				KnowledgeBaseID: kbID, KnowledgeID: binding.OwnerID,
				DocumentVersion: version, ContentHash: contentHash, Operation: op,
			}, nil
		}
		if externalMachineGrant(grant) {
			if _, err := l.machineGrantPolicy(fresh, grant, resource); err != nil {
				if errors.Is(err, access.ErrForbidden) {
					continue
				}
				return empty, err
			}
		} else if !l.liveMachineOwner(db, grant, resource.TenantID) ||
			denyIfReferenceDetached(db, resource, grant) != nil {
			continue
		}
		return access.GrantAuthority{
			PrincipalType: principal.Type, PrincipalID: principal.ID, UserID: issuerUserID,
			TenantID: caller.TenantID, CredentialKeyID: credentialKeyID,
			OwnerType: binding.OwnerType, OwnerID: binding.OwnerID,
			ContentHash: grant.ContentHash, Operation: op,
		}, nil
	}
	if err := fresh.Err(); err != nil {
		return empty, err
	}
	if sourceDenial != nil {
		return empty, sourceDenial
	}
	return empty, access.ErrForbidden
}

func knowledgeOwnerSourceDenied(err error) bool {
	return errors.Is(err, types.ErrLegacySourceRestricted) || errors.Is(err, types.ErrPrivateKnowledgeBase)
}

// Multiple relations for one owner use the stricter byte operation. A derived
// image relation must never downgrade an original-file or attachment binding.
func grantBindingOperation(bindings []resourceOwnerBinding, owner resourceOwnerBinding) types.ResourceOperation {
	for _, binding := range bindings {
		if binding.OwnerType == owner.OwnerType && binding.OwnerID == owner.OwnerID &&
			(binding.Relation == types.ResourceRelationSourceFile ||
				binding.Relation == types.ResourceRelationAttachment) {
			return types.ResourceDownload
		}
	}
	return types.ResourceRead
}

// knowledgeBaseOf resolves the KB a knowledge row currently belongs to. A moved
// document therefore pins its new KB and the old capability stops matching.
func knowledgeBaseOf(db *gorm.DB, tenantID uint64, knowledgeID string) (string, bool) {
	kbID, err := knowledgeBaseForGrant(db, tenantID, knowledgeID)
	return kbID, err == nil
}

func knowledgeBaseForGrant(db *gorm.DB, tenantID uint64, knowledgeID string) (string, error) {
	var row struct {
		KnowledgeBaseID string
	}
	if err := db.Table("knowledges").Select("knowledge_base_id").
		Where("id=? AND tenant_id=? AND deleted_at IS NULL", knowledgeID, tenantID).
		Take(&row).Error; err != nil {
		return "", machineRowError(err)
	}
	if row.KnowledgeBaseID == "" {
		return "", access.ErrForbidden
	}
	return row.KnowledgeBaseID, nil
}

// machineGrantContentEvidence returns the pinned content hash/version for a
// machine-issued knowledge read, matching the redemption check exactly.
func machineGrantContentEvidence(
	db *gorm.DB, resource *types.StoredResource, knowledgeID string,
) (string, int64, error) {
	var life struct {
		FileHash         string
		EmbeddingModelID string
		UpdatedAt        time.Time
	}
	if err := db.Raw(`SELECT k.file_hash,k.updated_at,COALESCE(kb.embedding_model_id,'') AS embedding_model_id
FROM knowledges k LEFT JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id AND kb.tenant_id=k.tenant_id
WHERE k.id=? AND k.tenant_id=? AND k.deleted_at IS NULL`,
		knowledgeID, resource.TenantID).Scan(&life).Error; err != nil {
		return "", 0, err
	}
	if life.UpdatedAt.IsZero() {
		return "", 0, access.ErrForbidden
	}
	return machineGrantContentHash(resource.ContentHash, life.FileHash, life.UpdatedAt,
		life.EmbeddingModelID), life.UpdatedAt.UnixNano(), nil
}
