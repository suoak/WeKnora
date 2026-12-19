package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

func externalMachineGrant(g *types.ResourceAccessGrant) bool {
	return g != nil && (g.IssuerPrincipalType == types.PrincipalMCPEndpoint ||
		g.IssuerPrincipalType == types.PrincipalIMUser || g.IssuerPrincipalType == types.PrincipalEmbedSession ||
		g.IssuerPrincipalType == types.PrincipalEmbedVisitor)
}

type machineCredentialPinKey struct{}

// Only liveMachineContext installs this server-derived credential digest. The
// outer authority pin composes it with the existing content/lifecycle pin;
// StoredResource.ContentHash continues to describe the bytes themselves.
func machineCredentialContentHash(ctx context.Context, g *types.ResourceAccessGrant, contentHash string) string {
	if g.IssuerPrincipalType != types.PrincipalMCPEndpoint && g.IssuerPrincipalType != types.PrincipalEmbedSession {
		return contentHash
	}
	credential, _ := ctx.Value(machineCredentialPinKey{}).(string)
	if credential == "" || contentHash == "" {
		return ""
	}
	return assetFactDigest([]any{
		"machine-credential-v1", g.IssuerPrincipalType, g.IssuerPrincipalID,
		contentHash, credential,
	})
}

func machineRowError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return access.ErrForbidden
	}
	return err
}

// The content pin includes the lifecycle generation so a trash/restore round
// trip cannot revive a URL, even when the document bytes did not change.
func machineLifecycleContentHash(contentHash string, version int64) string {
	return assetFactDigest([]any{contentHash, version})
}

func currentMachineContentHash(db *gorm.DB, tenant uint64, knowledgeID, contentHash string) (string, error) {
	var lifecycle struct{ Version int64 }
	err := db.Table("knowledge_asset_lifecycles").Select("version").
		Where("tenant_id=? AND knowledge_id=?", tenant, knowledgeID).Take(&lifecycle).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	return machineLifecycleContentHash(contentHash, lifecycle.Version), nil
}

// A knowledge read supplied by a separate retrieve/wiki tool does not depend
// on ask's agent. Chat owners always depend on ask, as does ask-only retrieval.
func requireMachineMCPAskAgent(ctx context.Context, db *gorm.DB, g *types.ResourceAccessGrant) error {
	endpoint, _ := ctx.Value(types.MCPEndpointContextKey).(*types.MCPEndpoint)
	if endpoint == nil {
		return access.ErrForbidden
	}
	if g.OwnerType == types.ResourceOwnerKnowledge {
		independent := make([]string, 0, len(endpoint.Tools))
		for _, tool := range endpoint.Tools {
			if strings.TrimSpace(tool) != types.MCPEndpointToolAsk {
				independent = append(independent, tool)
			}
		}
		capabilities := types.MCPEndpointCapabilitiesForTools(independent)
		if containsID(capabilities, string(types.APIKeyCapabilityRetrieve)) {
			return nil
		}
	}
	if !endpoint.HasTool(types.MCPEndpointToolAsk) {
		return access.ErrForbidden
	}
	agentID := strings.TrimSpace(endpoint.DefaultAgentID)
	if agentID == "" {
		agentID = types.BuiltinQuickAnswerID
	}
	var row types.CustomAgent
	agent := &row
	err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", agentID, endpoint.TenantID).Take(agent).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && types.IsBuiltinAgentID(agentID) {
		agent = types.GetBuiltinAgentWithContext(ctx, agentID, endpoint.TenantID)
	} else if err != nil {
		return machineRowError(err)
	}
	if !types.MCPEndpointAgentAllowed(agent, endpoint.TenantID) {
		return access.ErrForbidden
	}
	return nil
}

// liveMachineContext reconstructs only production machine identity and scope.
// Endpoint tokens authenticate the endpoint itself: they have no tenant API key
// row, so a nonzero CredentialKeyID is an invalid credential linkage.
func (l *AssetResourceAccessLoader) liveMachineContext(ctx context.Context,
	g *types.ResourceAccessGrant,
) (context.Context, string, error) {
	if !externalMachineGrant(g) || g.IssuerUserID != "" || g.CredentialKeyID != 0 ||
		g.IssuerPrincipalType == types.PrincipalEmbedVisitor {
		return nil, "", access.ErrForbidden
	}
	fresh := freshGrantPolicyContext(ctx)
	if err := fresh.Err(); err != nil {
		return nil, "", err
	}
	db := l.db.WithContext(fresh)
	if err := requireActiveGrantTenants(db, g.IssuerTenantID, g.IssuerTenantID); err != nil {
		return nil, "", err
	}
	parts := strings.SplitN(g.IssuerPrincipalID, ":", 4)
	if len(parts) < 2 || parts[0] != tenantIDString(g.IssuerTenantID) || parts[1] == "" {
		return nil, "", access.ErrForbidden
	}
	fresh = types.WithCaller(fresh, types.Caller{TenantID: g.IssuerTenantID, Role: types.TenantRoleViewer})
	fresh = types.WithPrincipal(fresh, types.Principal{Type: g.IssuerPrincipalType, ID: g.IssuerPrincipalID})
	fresh = types.WithExecutionTenant(fresh, g.IssuerTenantID)
	// Queries and their policy callbacks must see the rebuilt machine identity,
	// including the embed session lookup below, rather than the stripped phase.
	db = l.db.WithContext(fresh)
	agentID := ""
	switch g.IssuerPrincipalType {
	case types.PrincipalMCPEndpoint:
		if len(parts) != 2 {
			return nil, "", access.ErrForbidden
		}
		var endpoint types.MCPEndpoint
		if err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", parts[1], g.IssuerTenantID).
			Take(&endpoint).Error; err != nil {
			return nil, "", machineRowError(err)
		}
		if !endpoint.Enabled || endpoint.TokenHash == "" {
			return nil, "", access.ErrForbidden
		}
		scope := types.MCPEndpointScope(&endpoint)
		fresh = types.WithTenantAPIKeyScope(fresh, scope)
		fresh = context.WithValue(fresh, types.MCPEndpointContextKey, &endpoint)
		fresh = context.WithValue(fresh, machineCredentialPinKey{}, assetFactDigest([]any{endpoint.TokenHash}))
	case types.PrincipalIMUser:
		if len(parts) != 4 || parts[2] == "" || strings.TrimSpace(parts[3]) == "" {
			return nil, "", access.ErrForbidden
		}
		var channel struct {
			AgentID, Platform string
			Enabled           bool
		}
		if err := db.Table("im_channels").Select("agent_id,platform,enabled").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", parts[1], g.IssuerTenantID).
			Take(&channel).Error; err != nil {
			return nil, "", machineRowError(err)
		}
		if !channel.Enabled || channel.Platform != parts[2] {
			return nil, "", access.ErrForbidden
		}
		agentID = channel.AgentID
	case types.PrincipalEmbedSession:
		if len(parts) != 3 || parts[2] == "" {
			return nil, "", access.ErrForbidden
		}
		var channel types.EmbedChannel
		if err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", parts[1], g.IssuerTenantID).
			Take(&channel).Error; err != nil {
			return nil, "", machineRowError(err)
		}
		if !channel.Enabled || channel.PublishToken == "" {
			return nil, "", access.ErrForbidden
		}
		fresh = context.WithValue(fresh, machineCredentialPinKey{}, assetFactDigest([]any{channel.PublishToken}))
		var session types.Session
		if err := db.Select("id,user_id,description").Where("id=? AND tenant_id=? AND deleted_at IS NULL",
			parts[2], g.IssuerTenantID).Take(&session).Error; err != nil {
			return nil, "", machineRowError(err)
		}
		p := types.EmbedSessionPrincipal(g.IssuerTenantID, parts[1], parts[2])
		if session.UserID != p.StorageID() || session.Description != EmbedSessionDescription(parts[1]) {
			return nil, "", access.ErrForbidden
		}
		agentID = channel.AgentID
	}
	if g.IssuerPrincipalType != types.PrincipalMCPEndpoint {
		if agentID == "" {
			return nil, "", access.ErrForbidden
		}
		var agent types.CustomAgent
		if err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", agentID, g.IssuerTenantID).
			Take(&agent).Error; err != nil {
			return nil, "", machineRowError(err)
		}
	}
	return fresh, agentID, nil
}

// machineGrantPolicy is shared by issuance, redemption, and the context returned
// to storage. No request claims survive this policy phase.
func (l *AssetResourceAccessLoader) machineGrantPolicy(ctx context.Context, g *types.ResourceAccessGrant,
	resource *types.StoredResource,
) (context.Context, error) {
	live, agentID, err := l.liveMachineContext(ctx, g)
	if err != nil {
		return nil, err
	}
	if g.Operation != string(types.ResourceRead) || resource == nil || g.OwnerID == "" {
		return nil, access.ErrForbidden
	}
	db := l.db.WithContext(live)
	if g.OwnerType == types.ResourceOwnerKnowledge {
		// Source denial must be observed even when this origin is outside the
		// endpoint scope. Otherwise a later chat owner could hide that denial.
		if err := l.denyIfResourceNotReadable(db, g); err != nil {
			return nil, err
		}
	}
	if g.IssuerPrincipalType == types.PrincipalMCPEndpoint {
		scope, _ := types.TenantAPIKeyScopeFromContext(live)
		capability := types.APIKeyCapabilityRetrieve
		if g.OwnerType != types.ResourceOwnerKnowledge {
			capability = types.APIKeyCapabilityChat
		}
		if !scope.HasCapability(capability) {
			return nil, access.ErrForbidden
		}
		if g.OwnerType == types.ResourceOwnerKnowledge && !scope.AllowsKnowledgeBases([]string{g.KnowledgeBaseID}) {
			return nil, access.ErrForbidden
		}
	}
	if g.IssuerPrincipalType == types.PrincipalMCPEndpoint {
		if err := requireMachineMCPAskAgent(live, db, g); err != nil {
			return nil, err
		}
	}
	if err := requireActiveGrantTenants(db, g.IssuerTenantID, resource.TenantID); err != nil {
		return nil, err
	}
	var bindings int64
	if err := db.Table("resource_bindings").Where("resource_id=? AND tenant_id=? AND owner_type=? AND owner_id=?",
		resource.ID, resource.TenantID, g.OwnerType, g.OwnerID).Count(&bindings).Error; err != nil {
		return nil, err
	}
	if bindings == 0 {
		return nil, access.ErrForbidden
	}
	if g.OwnerType != types.ResourceOwnerKnowledge {
		if g.KnowledgeBaseID != "" || g.KnowledgeID != "" || g.DocumentVersion != 0 {
			return nil, access.ErrForbidden
		}
		if err := l.machineGrantOwner(live, db, g, resource, agentID); err != nil {
			return nil, err
		}
		if err := l.machineChatKnowledgeOrigin(live, g, resource); err != nil {
			return nil, err
		}
		return live, nil
	}
	if g.KnowledgeID != g.OwnerID || g.KnowledgeBaseID == "" {
		return nil, access.ErrForbidden
	}
	var kb types.KnowledgeBase
	if err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", g.KnowledgeBaseID, resource.TenantID).
		Take(&kb).Error; err != nil {
		return nil, machineRowError(err)
	}
	if kb.IsTemporary || kb.PrivateOwnerID != "" {
		return nil, access.ErrForbidden
	}
	var private int64
	if err := db.Table("feishu_private_kbs").Where("kb_id=?", kb.ID).Count(&private).Error; err != nil {
		return nil, err
	}
	if private != 0 {
		return nil, access.ErrForbidden
	}
	if agentID != "" {
		var agent types.CustomAgent
		if err := db.Where("id=? AND tenant_id=? AND deleted_at IS NULL", agentID, g.IssuerTenantID).
			Take(&agent).Error; err != nil {
			return nil, machineRowError(err)
		}
		// "all" follows the caller's currently reachable KBs; an explicit
		// selection is an additional constraint, including for shared KBs.
		mode := agent.Config.KBSelectionMode
		if mode == "" {
			mode = "selected" // Owned agents historically stored only the configured KB list.
		}
		if mode != "all" && (mode != "selected" || !containsID(agent.Config.KnowledgeBases, kb.ID)) {
			return nil, access.ErrForbidden
		}
	}
	var agents access.AgentShareLookup = l.agents
	if g.IssuerPrincipalType == types.PrincipalMCPEndpoint {
		// Match mcpserver.resolveKB: endpoint reads require a direct KB share,
		// never an unrelated shared agent that remains after share withdrawal.
		agents = nil
	}
	resolved, err := access.ResolveKB(live, access.KBRequest{
		Caller: types.CallerFromContext(live), AgentID: agentID,
	}, &kb, types.OrgRoleViewer, l.shares, agents)
	if err != nil {
		return nil, err
	}
	live = resolved.Context(live)
	if l.document != nil && l.document.enabled {
		if l.document.reader == nil {
			return nil, access.ErrForbidden
		}
		if _, err := l.document.reader.Authorize(live, kb.ID, g.KnowledgeID, types.DocumentRead); err != nil {
			return nil, err
		}
	}
	return live, nil
}

func (l *AssetResourceAccessLoader) machineGrantOwner(ctx context.Context, db *gorm.DB,
	g *types.ResourceAccessGrant, resource *types.StoredResource, agentID string,
) error {
	if resource.TenantID != g.IssuerTenantID || resource.ContentHash == "" || g.ContentHash == "" ||
		machineCredentialContentHash(ctx, g, resource.ContentHash) != g.ContentHash {
		return access.ErrForbidden
	}
	var owner struct {
		SessionID, ResourceRef string
		ImageRefs              types.JSON
	}
	switch g.OwnerType {
	case types.ResourceOwnerMessage:
		if err := db.Table("messages").Select("session_id").Where("id=? AND deleted_at IS NULL", g.OwnerID).
			Take(&owner).Error; err != nil {
			return machineRowError(err)
		}
	case types.ResourceOwnerTemporaryDocument:
		if err := db.Table("temporary_documents").Select("session_id,resource_ref,image_refs").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL AND "+temporaryDocumentLiveSQL(db)+" AND status IN ?",
				g.OwnerID, resource.TenantID, time.Now().UTC(), []string{"uploaded", "processing", "ready"}).
			Take(&owner).Error; err != nil {
			return machineRowError(err)
		}
		reference := types.BuildResourcePath(resource.Handle)
		matched := owner.ResourceRef == reference
		for _, image := range temporaryDocumentImageRefs(owner.ImageRefs) {
			matched = matched || image.URL == reference || image.OriginalRef == reference
		}
		if !matched {
			return access.ErrForbidden
		}
	default:
		return access.ErrForbidden
	}
	var session types.Session
	if owner.SessionID == "" {
		return access.ErrForbidden
	}
	if err := db.Select("id,user_id,description").Where("id=? AND tenant_id=? AND deleted_at IS NULL",
		owner.SessionID, resource.TenantID).Take(&session).Error; err != nil {
		return machineRowError(err)
	}
	p, _ := types.PrincipalFromContext(ctx)
	if g.IssuerPrincipalType == types.PrincipalIMUser {
		parts := strings.SplitN(g.IssuerPrincipalID, ":", 4)
		var mappings int64
		if err := db.Table("im_channel_sessions").Where("session_id=? AND tenant_id=? AND im_channel_id=? AND "+
			"platform=? AND user_id=? AND agent_id=? AND status='active' AND deleted_at IS NULL",
			session.ID, g.IssuerTenantID, parts[1], parts[2], parts[3], agentID).Count(&mappings).Error; err != nil {
			return err
		}
		if mappings != 1 {
			return access.ErrForbidden
		}
	} else if session.UserID != p.StorageID() {
		return access.ErrForbidden
	}
	if g.IssuerPrincipalType == types.PrincipalEmbedSession {
		parts := strings.SplitN(g.IssuerPrincipalID, ":", 3)
		if session.ID != parts[2] || session.Description != EmbedSessionDescription(parts[1]) {
			return access.ErrForbidden
		}
	}
	return denyIfReferenceDetached(db, resource, g)
}
