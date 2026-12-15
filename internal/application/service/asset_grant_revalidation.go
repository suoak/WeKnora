package service

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// RevalidateIssuedGrant re-derives the current authorization facts for the
// exact issuer recorded on a capability row and applies the same per-operation
// decision used for live requests. It owns no policy of its own: identity,
// membership, credential, KB/agent share, portal, source and document checks
// all come from existing live stores. A missing or changed dependency is a
// denial, never an inheritance.
//
// The token is transport only. This is the redemption gate that turns a
// persisted issuer into a present-tense decision; it never widens the recorded
// operation, audience or content version, and it never consults request-supplied
// identity.
func (l *AssetResourceAccessLoader) RevalidateIssuedGrant(
	ctx context.Context, grant *types.ResourceAccessGrant,
) error {
	if l == nil || l.db == nil || grant == nil {
		return access.ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if grant.RevokedAt != nil || !grant.ExpiresAt.After(now) {
		return access.ErrForbidden
	}
	op := types.ResourceOperation(grant.Operation)
	// Byte operations come from persisted owner relations, never URL options.
	if (op != types.ResourceRead && op != types.ResourceDownload) || grant.AccessScope != string(op) {
		return access.ErrForbidden
	}
	if grant.AuthorityVersion != types.ResourceGrantAuthorityVersion {
		// Version 0 is a pre-authority row (or a mixed-version writer). It
		// proves no issuer and must not resolve.
		return access.ErrForbidden
	}
	if grant.ResourceID == "" || grant.IssuerTenantID == 0 || grant.IssuerPrincipalType == "" ||
		grant.IssuerPrincipalID == "" {
		return access.ErrForbidden
	}

	// A fresh policy phase: no cached portal snapshot, no legacy read scope,
	// and no request-carried values. Cancellation and deadline still follow the
	// incoming HTTP request so aborted downloads stop expensive checks.
	fresh := freshGrantPolicyContext(ctx)
	db := l.db.WithContext(fresh)

	resource, err := loadGrantResource(db, grant.ResourceID)
	if err != nil {
		return err
	}
	if err := requireActiveGrantTenants(db, grant.IssuerTenantID, resource.TenantID); err != nil {
		return err
	}
	if err := fresh.Err(); err != nil {
		return err
	}
	if grant.OwnerType != types.ResourceOwnerSystemTask {
		bindings, err := loadResourceOwnerBindings(db, resource)
		if err != nil {
			return err
		}
		found := false
		for _, binding := range bindings {
			if binding.OwnerType == grant.OwnerType && binding.OwnerID == grant.OwnerID {
				found = true
				if grantBindingOperation(bindings, binding) != op {
					return access.ErrForbidden
				}
			}
		}
		if !found {
			return access.ErrForbidden
		}
	}
	fresh = types.WithExecutionTenant(fresh, grant.IssuerTenantID)
	db = l.db.WithContext(fresh)

	switch grant.IssuerPrincipalType {
	case types.PrincipalWebUser:
		return l.revalidateWebIssuer(fresh, db, op, grant, resource, now)
	case types.PrincipalIMUser, types.PrincipalMCPEndpoint, types.PrincipalAPITenant,
		types.PrincipalAPIExternalUser, types.PrincipalEmbedSession, types.PrincipalEmbedVisitor,
		types.PrincipalSystemTask:
		return l.revalidateMachineIssuer(fresh, db, op, grant, resource, now)
	default:
		return access.ErrForbidden
	}
}

// loadGrantResource reads the persisted object identity. The resource tenant is
// authoritative for the binding/ref checks; the issuer tenant separately scopes
// the caller's live membership and credential.
func loadGrantResource(db *gorm.DB, resourceID string) (*types.StoredResource, error) {
	var resource types.StoredResource
	if err := db.Table("resources").
		Select("id,tenant_id,handle,state,lifecycle,content_hash,physical_path,expires_at").
		Where("id=?", resourceID).Take(&resource).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, access.ErrForbidden
		}
		return nil, err
	}
	if resource.TenantID == 0 || resource.State != types.ResourceStateActive ||
		(resource.ExpiresAt != nil && !resource.ExpiresAt.After(nowUTC())) {
		return nil, access.ErrForbidden
	}
	return &resource, nil
}

func nowUTC() time.Time { return time.Now().UTC() }

// revalidateWebIssuer replays the human identity chain: account active, tenant
// membership live, Personal MCP key still owned by that user, then the ordinary
// KB share / source / document composition.
func (l *AssetResourceAccessLoader) revalidateWebIssuer(
	fresh context.Context, db *gorm.DB, op types.ResourceOperation,
	grant *types.ResourceAccessGrant, resource *types.StoredResource, now time.Time,
) error {
	if grant.IssuerUserID == "" || types.IsSyntheticUserID(grant.IssuerUserID) ||
		grant.IssuerPrincipalID != grant.IssuerUserID {
		return access.ErrForbidden
	}
	var identity assetAccessIdentity
	if err := db.Table("users").Select("id,is_active,is_system_admin,updated_at").
		Where("id=? AND deleted_at IS NULL", grant.IssuerUserID).Take(&identity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return access.ErrForbidden
		}
		return err
	}
	if !identity.IsActive {
		return access.ErrUnauthorized
	}
	var member types.TenantMember
	err := db.Table("tenant_members").
		Where("user_id=? AND tenant_id=? AND deleted_at IS NULL", grant.IssuerUserID, grant.IssuerTenantID).
		Take(&member).Error
	memberActive := err == nil && member.Status == types.TenantMemberStatusActive && member.Role.IsValid()
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	liveCaller := types.Caller{TenantID: grant.IssuerTenantID, UserID: grant.IssuerUserID}.Normalize()
	if memberActive {
		liveCaller.Role = member.Role
	}
	// Rebuild the complete persisted web identity, not just the caller. The
	// private-KB guard and DocumentReader require Principal, UserIDContextKey
	// and Caller.UserID to agree and never accept an anonymous request context.
	fresh = withWebGrantIdentity(fresh, grant.IssuerUserID, grant.IssuerTenantID, liveCaller.Role)
	if err := fresh.Err(); err != nil {
		return err
	}
	keyVersion, keyCtx, err := l.liveIssuedCredential(fresh, op, grant)
	if err != nil {
		return err
	}
	db = l.db.WithContext(keyCtx)
	if grant.OwnerType == "" || grant.OwnerID == "" {
		return access.ErrForbidden
	}
	if !resourceBindingLive(db, resource, grant.OwnerType, grant.OwnerID) {
		return access.ErrForbidden
	}
	if grant.OwnerType != types.ResourceOwnerKnowledge {
		// Message- and temporary-document-bound capabilities are re-derived
		// from the live owner record and the exact reference, never from a
		// borrowed KB membership.
		if resource.ContentHash == "" || resource.ContentHash != grant.ContentHash ||
			!webGrantOwnerAllowed(keyCtx, db, resource, grant, memberActive) {
			return access.ErrForbidden
		}
		return denyIfReferenceDetached(db, resource, grant)
	}
	ref := access.ResourceRef{
		TenantID: resource.TenantID, KBID: grant.KnowledgeBaseID, KnowledgeID: grant.KnowledgeID,
	}
	if ref.KBID == "" || ref.KnowledgeID == "" || ref.KnowledgeID != grant.OwnerID {
		return access.ErrForbidden
	}
	batch, err := l.loadFacts(keyCtx, op, []access.ResourceRef{ref},
		liveCaller, member, memberActive, identity, keyVersion)
	if err != nil {
		return err
	}
	if len(batch.Facts) != 1 {
		return access.ErrForbidden
	}
	fact := batch.Facts[0]
	// The pinned content version is part of the capability: a republished,
	// re-parsed or moved document invalidates the old URL instead of silently
	// widening it to the new bytes.
	if fact.Versions.Content == "" || grant.ContentHash != fact.Versions.Content {
		return access.ErrForbidden
	}
	if grant.DocumentVersion != 0 && grant.DocumentVersion != fact.Versions.Lifecycle {
		return access.ErrForbidden
	}
	if !access.ResourceOperationAllowed(op, fact, now) {
		return access.ErrForbidden
	}
	return nil
}

// revalidateMachineIssuer handles principals that are not WeKnora accounts.
// They are authorized by their own live record plus the exact owner binding the
// capability was issued through — never by a borrowed human membership and
// never by a blanket exemption.
func (l *AssetResourceAccessLoader) revalidateMachineIssuer(
	fresh context.Context, db *gorm.DB, op types.ResourceOperation,
	grant *types.ResourceAccessGrant, resource *types.StoredResource, _ time.Time,
) error {
	if op != types.ResourceRead && (op != types.ResourceDownload || !tenantAPIGrant(grant)) {
		return access.ErrForbidden
	}
	if !l.liveMachineIssuer(db, grant) {
		return access.ErrForbidden
	}
	if grant.IssuerPrincipalType == types.PrincipalSystemTask {
		return l.revalidateSystemTaskIssuer(db, grant, resource)
	}
	if grant.OwnerType == "" || grant.OwnerID == "" {
		return access.ErrForbidden
	}
	if !resourceBindingLive(db, resource, grant.OwnerType, grant.OwnerID) {
		return access.ErrForbidden
	}
	if !l.liveMachineOwner(db, grant, resource.TenantID) {
		return access.ErrForbidden
	}
	if grant.OwnerType != types.ResourceOwnerKnowledge {
		return denyIfReferenceDetached(db, resource, grant)
	}
	if grant.KnowledgeID != grant.OwnerID || grant.KnowledgeBaseID == "" {
		return access.ErrForbidden
	}
	if !l.machineIssuerReachesKnowledgeBase(fresh, db, grant) {
		return access.ErrForbidden
	}
	return l.denyIfResourceNotReadable(db, grant)
}

// revalidateSystemTaskIssuer replays a worker rendering's narrow provenance: the
// recorded workspace/knowledge base must still be live and the object must still
// be an unbound temporary rendering in that workspace. It claims no document.
func (l *AssetResourceAccessLoader) revalidateSystemTaskIssuer(
	db *gorm.DB, grant *types.ResourceAccessGrant, resource *types.StoredResource,
) error {
	if grant.OwnerType != types.ResourceOwnerSystemTask || grant.OwnerID != grant.ResourceID ||
		grant.KnowledgeID != "" || grant.KnowledgeBaseID == "" || grant.IssuerUserID != "" ||
		grant.IssuerPrincipalID != tenantIDString(grant.IssuerTenantID)+":"+grant.KnowledgeBaseID {
		return access.ErrForbidden
	}
	if resource.Lifecycle != types.ResourceLifecycleTemporary || resource.ContentHash == "" ||
		grant.ContentHash != resource.ContentHash || resource.TenantID != grant.IssuerTenantID {
		return access.ErrForbidden
	}
	var bound int64
	if err := db.Table("resource_bindings").Where("resource_id=?", resource.ID).Count(&bound).Error; err != nil {
		return err
	}
	if bound != 0 {
		return access.ErrForbidden
	}
	live, err := knowledgeBaseLive(db, grant.KnowledgeBaseID, grant.IssuerTenantID)
	if err != nil {
		return err
	}
	if !live {
		return access.ErrForbidden
	}
	return nil
}

// authorizedKnowledgeBaseForMachine re-applies the per-principal knowledge-base
// allowlist that bounded the original request. MCP endpoints and tenant API keys
// carry an explicit allowlist; IM channels and embed channels are scoped through
// their agent's knowledge selection at request time and are rechecked through
// the live share requirement below instead.
func authorizedKnowledgeBaseForMachine(
	db *gorm.DB, principalType, principalID string, issuerTenant uint64, kbID string,
) bool {
	switch principalType {
	case types.PrincipalMCPEndpoint:
		endpointID, ok := principalPart(principalID, issuerTenant, 1)
		if !ok {
			return false
		}
		var row struct {
			KnowledgeBaseIDs types.StringArray
			Tools            types.StringArray
		}
		if err := db.Table("mcp_endpoints").Select("knowledge_base_ids,tools").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", endpointID, issuerTenant).
			Take(&row).Error; err != nil {
			return false
		}
		// The endpoint's current tool allowlist must still include a reading
		// capability; a tool removed after issuance retracts the URL.
		retrieves := false
		for _, capability := range types.MCPEndpointCapabilitiesForTools(row.Tools) {
			if capability == string(types.APIKeyCapabilityRetrieve) {
				retrieves = true
				break
			}
		}
		return retrieves && (len(row.KnowledgeBaseIDs) == 0 || containsID(row.KnowledgeBaseIDs, kbID))
	case types.PrincipalAPITenant, types.PrincipalAPIExternalUser:
		// The credential itself was already required live by liveMachineIssuer.
		return true
	case types.PrincipalIMUser, types.PrincipalEmbedSession, types.PrincipalEmbedVisitor:
		return true
	}
	return false
}

func containsID(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

// machineIssuerReachesKnowledgeBase re-checks the tenant-level reachability of a
// knowledge-bound machine capability. Machine principals have no workspace
// membership, so the KB either belongs to the issuer's workspace or is one the
// endpoint/channel/credential is configured for, and a cross-tenant read must
// still be backed by a live organization share.
func (l *AssetResourceAccessLoader) machineIssuerReachesKnowledgeBase(
	ctx context.Context, db *gorm.DB, grant *types.ResourceAccessGrant,
) bool {
	if tenantAPIGrant(grant) {
		return l.tenantAPIKnowledgeAllowed(ctx, grant)
	}
	if !authorizedKnowledgeBaseForMachine(db, grant.IssuerPrincipalType, grant.IssuerPrincipalID,
		grant.IssuerTenantID, grant.KnowledgeBaseID) {
		return false
	}
	var ownerTenant uint64
	if err := db.Table("knowledge_bases").Select("tenant_id").
		Where("id=? AND deleted_at IS NULL", grant.KnowledgeBaseID).Scan(&ownerTenant).Error; err != nil {
		return false
	}
	if ownerTenant == 0 {
		return false
	}
	if ownerTenant == grant.IssuerTenantID {
		return true
	}
	// A shared knowledge base is read under the owner's workspace; the share is
	// the only thing that bridges the two tenants and it must still be live.
	if l.shares == nil {
		return false
	}
	role, shared, err := l.shares.CheckTenantKBPermission(ctx, grant.KnowledgeBaseID,
		grant.IssuerTenantID, types.TenantRoleViewer)
	return err == nil && shared && role.IsValid() && role.HasPermission(types.OrgRoleViewer)
}

// liveMachineIssuer re-applies the exact machine principal policy for the
// issuer class. These principals have no tenant membership; they are authorized
// by their own live record (channel/endpoint/key enabled, tenant active).
func (l *AssetResourceAccessLoader) liveMachineIssuer(db *gorm.DB, grant *types.ResourceAccessGrant) bool {
	var tenantActive int64
	if err := db.Table("tenants").Where("id=? AND status='active' AND deleted_at IS NULL",
		grant.IssuerTenantID).Count(&tenantActive).Error; err != nil || tenantActive != 1 {
		return false
	}
	switch grant.IssuerPrincipalType {
	case types.PrincipalIMUser:
		channelID, ok := principalPart(grant.IssuerPrincipalID, grant.IssuerTenantID, 1)
		if !ok {
			return false
		}
		return rowEnabled(db, "im_channels", channelID, grant.IssuerTenantID)
	case types.PrincipalMCPEndpoint:
		endpointID, ok := principalPart(grant.IssuerPrincipalID, grant.IssuerTenantID, 1)
		if !ok {
			return false
		}
		return rowEnabled(db, "mcp_endpoints", endpointID, grant.IssuerTenantID)
	case types.PrincipalEmbedSession, types.PrincipalEmbedVisitor:
		channelID, ok := principalPart(grant.IssuerPrincipalID, grant.IssuerTenantID, 1)
		if !ok {
			return false
		}
		return rowEnabled(db, "embed_channels", channelID, grant.IssuerTenantID)
	case types.PrincipalAPITenant, types.PrincipalAPIExternalUser:
		_, err := l.liveTenantAPIGrantContext(db.Statement.Context, grant)
		return err == nil
	case types.PrincipalSystemTask:
		// Workers have no credential. The tenant record above and the exact
		// owner binding below are the whole boundary; no human identity is
		// synthesized and no KB membership is claimed.
		return true
	}
	return false
}

// liveMachineOwner rechecks the durable owner a machine/worker rendered a file
// for. A deleted message, expired temporary document or revoked knowledge
// source stops the capability. The owner row is looked up under the workspace
// that holds the resource, which for a shared knowledge base is the KB owner's
// tenant rather than the machine issuer's workspace.
func (l *AssetResourceAccessLoader) liveMachineOwner(
	db *gorm.DB, grant *types.ResourceAccessGrant, ownerTenant uint64,
) bool {
	if ownerTenant == 0 {
		return false
	}
	if tenantAPIGrant(grant) && grant.OwnerType != types.ResourceOwnerKnowledge {
		return l.tenantAPIOwnerAllowed(db.Statement.Context, grant, ownerTenant)
	}
	switch grant.OwnerType {
	case types.ResourceOwnerMessage:
		var message struct {
			ID, SessionID string
		}
		if err := db.Table("messages").Select("id,session_id").
			Where("id=? AND deleted_at IS NULL", grant.OwnerID).Take(&message).Error; err != nil {
			return false
		}
		var live int64
		if err := db.Table("sessions").Where("id=? AND tenant_id=? AND deleted_at IS NULL",
			message.SessionID, ownerTenant).Count(&live).Error; err != nil {
			return false
		}
		return live == 1
	case types.ResourceOwnerTemporaryDocument:
		var live int64
		if err := db.Table("temporary_documents").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL AND "+
				"status IN ('uploaded','processing','ready') AND expires_at > ?",
				grant.OwnerID, ownerTenant, time.Now().UTC()).Count(&live).Error; err != nil {
			return false
		}
		return live == 1
	case types.ResourceOwnerKnowledge:
		var live int64
		if err := db.Table("knowledges").Where("id=? AND tenant_id=? AND deleted_at IS NULL",
			grant.OwnerID, ownerTenant).Count(&live).Error; err != nil {
			return false
		}
		return live == 1
	case types.ResourceOwnerSystemTask:
		// The worker rendering is attributed to the object itself; its workspace,
		// temporary lifecycle and content version are rechecked separately.
		return grant.OwnerID == grant.ResourceID
	}
	return false
}

// resourceBindingLive requires the exact recorded binding to still exist for the
// resource. A capability whose owner stopped claiming the bytes is dead even
// while another owner keeps the object alive.
func resourceBindingLive(db *gorm.DB, resource *types.StoredResource, ownerType, ownerID string) bool {
	var live int64
	if err := db.Table("resource_bindings").
		Where("resource_id=? AND tenant_id=? AND owner_type=? AND owner_id=?",
			resource.ID, resource.TenantID, ownerType, ownerID).
		Count(&live).Error; err != nil {
		return false
	}
	return live > 0
}

// denyIfReferenceDetached rechecks that a non-knowledge owner still exposes the
// exact reference. A message artifact must retain its artifact binding; a
// message body resource must still appear in the message's persisted rendering
// fields. Editing a message therefore retracts its old links.
func denyIfReferenceDetached(
	db *gorm.DB, resource *types.StoredResource, grant *types.ResourceAccessGrant,
) error {
	if grant.OwnerType != types.ResourceOwnerMessage {
		return nil
	}
	var artifact int64
	if err := db.Table("resource_bindings").
		Where("resource_id=? AND tenant_id=? AND owner_type=? AND owner_id=? AND relation=?",
			resource.ID, resource.TenantID, types.ResourceOwnerMessage, grant.OwnerID,
			types.ResourceRelationArtifact).
		Count(&artifact).Error; err != nil {
		return access.ErrForbidden
	}
	if artifact > 0 {
		return nil
	}
	var message types.Message
	if err := db.Table("messages").
		Select("id,content,knowledge_references,images,agent_steps").
		Where("id=? AND deleted_at IS NULL", grant.OwnerID).Take(&message).Error; err != nil {
		return access.ErrForbidden
	}
	if !access.MessageReferencesFile(&message, types.BuildResourcePath(resource.Handle)) {
		return access.ErrForbidden
	}
	return nil
}

// denyIfResourceNotReadable applies the lifecycle/source/content gates that
// every file read must satisfy, independently of who is asking.
func (l *AssetResourceAccessLoader) denyIfResourceNotReadable(
	db *gorm.DB, grant *types.ResourceAccessGrant,
) error {
	resource, err := loadGrantResource(db, grant.ResourceID)
	if err != nil {
		return err
	}
	var life struct {
		State            assetlifecycle.State
		KnowledgeBaseID  string
		FileHash         string
		EmbeddingModelID string
		UpdatedAt        time.Time
	}
	if err := db.Raw(`SELECT COALESCE(a.state,'active') AS state,k.knowledge_base_id,k.file_hash,
k.updated_at,COALESCE(kb.embedding_model_id,'') AS embedding_model_id
FROM knowledges k
LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
LEFT JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id AND kb.tenant_id=k.tenant_id
WHERE k.id=? AND k.tenant_id=? AND k.deleted_at IS NULL`,
		grant.KnowledgeID, resource.TenantID).Scan(&life).Error; err != nil {
		return err
	}
	if life.KnowledgeBaseID == "" || life.KnowledgeBaseID != grant.KnowledgeBaseID ||
		(life.State != "" && life.State != assetlifecycle.Active) {
		return access.ErrForbidden
	}
	if err := types.CheckKnowledgeSourceAuthority(db, grant.KnowledgeID, grant.KnowledgeBaseID); err != nil {
		return access.ErrForbidden
	}
	if grant.ContentHash == "" ||
		grant.ContentHash != machineGrantContentHash(resource.ContentHash, life.FileHash,
			life.UpdatedAt, life.EmbeddingModelID) {
		return access.ErrForbidden
	}
	if grant.DocumentVersion != 0 && grant.DocumentVersion != life.UpdatedAt.UnixNano() {
		return access.ErrForbidden
	}
	return nil
}

// machineGrantContentHash pins the content version for issuers that cannot run
// the human fact composition. Issuance and redemption must call it with the
// same live columns.
func machineGrantContentHash(resourceHash, fileHash string, updatedAt time.Time, embeddingModelID string) string {
	return assetFactDigest([]any{resourceHash, fileHash, updatedAt.UTC(), embeddingModelID})
}

// liveIssuedCredential re-reads the persisted Personal MCP key by id. A keyed
// grant must still present the same live owner/capability; an unkeyed grant
// must not silently acquire credential authority.
func (l *AssetResourceAccessLoader) liveIssuedCredential(
	ctx context.Context, op types.ResourceOperation, grant *types.ResourceAccessGrant,
) (int64, context.Context, error) {
	if grant.CredentialKeyID == 0 {
		return 0, ctx, nil
	}
	if grant.IssuerUserID == "" {
		return 0, ctx, access.ErrForbidden
	}
	// Redemption has no request scope to project, so the persisted operation is
	// the narrowing constraint: the live key must still carry the capability
	// that operation needs. liveCredentialFor then re-reads the row and checks
	// its own capabilities, so a key that lost retrieve stops resolving.
	capability := types.APIKeyCapabilityIngest
	if assetReadOperation(op) {
		capability = types.APIKeyCapabilityRetrieve
	}
	return l.liveCredentialFor(ctx, op,
		types.TenantAPIKeyScope{
			KeyID: grant.CredentialKeyID, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{string(capability)},
		},
		grant.IssuerUserID, grant.IssuerTenantID)
}

func rowEnabled(db *gorm.DB, table, id string, tenantID uint64) bool {
	// Postgres stores enabled as BOOLEAN and rejects `= 1`; SQLite stores it as
	// an integer and rejects a bare TRUE only through type affinity, so keep
	// each dialect literal.
	enabled := "enabled=1"
	if db.Name() == "postgres" {
		enabled = "enabled=TRUE"
	}
	var live int64
	if err := db.Table(table).
		Where("id=? AND tenant_id=? AND "+enabled+" AND deleted_at IS NULL", id, tenantID).
		Count(&live).Error; err != nil {
		return false
	}
	return live == 1
}

// principalPart extracts one colon-separated component of a principal id and
// verifies the leading tenant component still matches the recorded tenant.
func principalPart(ownerID string, tenantID uint64, index int) (string, bool) {
	parts := strings.Split(ownerID, ":")
	if len(parts) <= index || parts[0] != strconv.FormatUint(tenantID, 10) {
		return "", false
	}
	return parts[index], true
}
