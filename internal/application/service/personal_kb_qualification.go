package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PersonalKBTrashRequest is the server-side input for the dedicated personal
// container operation. Caller identity, qualification and manifest are loaded
// from current persisted state; no client flag grants personal status.
type PersonalKBTrashRequest struct {
	KnowledgeBaseID string `json:"knowledge_base_id"`
	Reason          string `json:"reason"`
	OperationID     string `json:"operation_id"`
}

// PersonalKBRestoreRequest restores a retained personal container by record ID.
type PersonalKBRestoreRequest struct {
	RecordID    string `json:"record_id"`
	OperationID string `json:"operation_id"`
}

// PersonalKBOperationResult reports the durable container result.
type PersonalKBOperationResult struct {
	KnowledgeBaseID string `json:"knowledge_base_id"`
	RecordID        string `json:"record_id"`
	Status          string `json:"status"`
	DocumentCount   int    `json:"document_count"`
}

// PersonalKBRecoveryEntry is safe governance metadata for a personal container.
type PersonalKBRecoveryEntry struct {
	ID              string     `json:"id"`
	KnowledgeBaseID string     `json:"knowledge_base_id"`
	TenantID        uint64     `json:"tenant_id"`
	Name            string     `json:"name"`
	Reason          string     `json:"reason"`
	TrashedAt       time.Time  `json:"trashed_at"`
	RestoredAt      *time.Time `json:"restored_at,omitempty"`
	DocumentCount   int        `json:"document_count"`
	Status          string     `json:"status"`
	CanRestore      bool       `json:"can_restore"`
}

// PersonalKBRecoveryPage lists personal containers visible to the caller.
type PersonalKBRecoveryPage struct {
	Items    []PersonalKBRecoveryEntry `json:"items"`
	Total    int64                     `json:"total"`
	Page     int                       `json:"page"`
	PageSize int                       `json:"page_size"`
}

type personalKBBase struct {
	TenantID        uint64 `json:"tenant_id"`
	OwnerID         string `json:"owner_id"`
	KnowledgeBaseID string `json:"knowledge_base_id"`
	CreatorID       string `json:"creator_id"`
	Type            string `json:"type"`
	PrivateOwnerID  string `json:"private_owner_id"`
}

type personalKBDocument struct {
	ID                  string              `json:"id"`
	Version             int64               `json:"version"`
	UpdatedAt           time.Time           `json:"updated_at"`
	FilePath            string              `json:"file_path"`
	FileHash            string              `json:"file_hash"`
	ParseStatus         string              `json:"parse_status"`
	EnableStatus        string              `json:"enable_status"`
	Metadata            types.JSON          `json:"metadata,omitempty"`
	Channel             string              `json:"channel"`
	Resources           []recycleReceiptRef `json:"resources,omitempty"`
	ResourceFingerprint string              `json:"resource_fingerprint,omitempty"`
	Recovery            types.JSON          `json:"recovery,omitempty"`
}

// recycleReceiptRef mirrors recycle.ResourceReceipt for server-internal JSON
// without exposing recovery material to HTTP responses.
type recycleReceiptRef struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type personalKBQualification struct {
	Base            personalKBBase
	KBUpdated       time.Time
	Documents       []personalKBDocument
	BaseDigest      string
	DocsDigest      string
	KnowledgeBaseID string
	TenantID        uint64
	OwnerID         string
}

func personalKBHash(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func personalKBErr(reason assetlifecycle.PersonalKBReason) error {
	return assetlifecycle.RejectPersonalKB(reason)
}

func personalKBMetadataMap(raw types.JSON) (map[string]any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	if value == nil {
		value = map[string]any{}
	}
	return value, nil
}

func personalKBString(value any) string {
	text, _ := value.(string)
	return text
}

// qualifyPersonalKBOwner applies the complete server-side qualification for one
// real owner account and KB. When allowDeleted is true, the KB must already be
// in retained container state and no active documents may remain.
func (s *AssetLifecycleService) qualifyPersonalKBOwner(
	_ context.Context, tx *gorm.DB, ownerID, kbID string, lock, allowDeleted bool,
) (*personalKBQualification, error) {
	if tx == nil || ownerID == "" || kbID == "" || types.IsSyntheticUserID(ownerID) {
		return nil, ErrInvalidAssetRequest
	}
	var user struct {
		ID       string
		TenantID *uint64
		IsActive bool
	}
	userQuery := tx.Table("users").Select("id,tenant_id,is_active").
		Where("id=? AND deleted_at IS NULL", ownerID)
	if lock && tx.Name() == "postgres" {
		userQuery = userQuery.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := userQuery.Take(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, access.ErrForbidden
		}
		return nil, err
	}
	if !user.IsActive || user.TenantID == nil || *user.TenantID == 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
	}
	home := *user.TenantID
	var tenant struct {
		ID     uint64
		Status string
	}
	if err := tx.Table("tenants").Select("id,status").
		Where("id=? AND deleted_at IS NULL", home).Take(&tenant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
		}
		return nil, err
	}
	if tenant.Status != "active" {
		return nil, personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
	}
	var memberCount, activeMemberCount int64
	if err := tx.Unscoped().Table("tenant_members").Where("tenant_id=?", home).Count(&memberCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("tenant_members").Where("tenant_id=? AND deleted_at IS NULL", home).
		Count(&activeMemberCount).Error; err != nil {
		return nil, err
	}
	var member struct {
		UserID    string
		Role      types.TenantRole
		Status    types.TenantMemberStatus
		DeletedAt *time.Time
	}
	memberQuery := tx.Table("tenant_members").Select("user_id,role,status,deleted_at").
		Where("tenant_id=? AND user_id=?", home, ownerID)
	if lock && tx.Name() == "postgres" {
		memberQuery = memberQuery.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := memberQuery.Take(&member).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, personalKBErr(assetlifecycle.KBReasonNotSolePersonalOwner)
		}
		return nil, err
	}
	if memberCount != 1 || activeMemberCount != 1 || member.UserID != ownerID ||
		member.Role != types.TenantRoleOwner || member.Status != types.TenantMemberStatusActive ||
		member.DeletedAt != nil {
		return nil, personalKBErr(assetlifecycle.KBReasonNotSolePersonalOwner)
	}
	var invitationCount int64
	if err := tx.Table("tenant_invitations").Where("tenant_id=?", home).Count(&invitationCount).Error; err != nil {
		return nil, err
	}
	if invitationCount != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonAmbiguousHomeOwnership)
	}
	var orgCount, ownedOrgCount, orgRequestCount int64
	if err := tx.Table("organization_tenant_members").Where("tenant_id=?", home).Count(&orgCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("organizations").Where("owner_tenant_id=?", home).Count(&ownedOrgCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("organization_join_requests").Where("tenant_id=?", home).
		Count(&orgRequestCount).Error; err != nil {
		return nil, err
	}
	if orgCount != 0 || ownedOrgCount != 0 || orgRequestCount != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonOrganizationWorkspace)
	}
	var kb struct {
		ID          string
		TenantID    uint64
		CreatorID   string
		Type        string
		IsTemporary bool
		UpdatedAt   time.Time
		DeletedAt   *time.Time
	}
	kbQuery := tx.Table("knowledge_bases").Select("id,tenant_id,creator_id,type,is_temporary,updated_at,deleted_at").
		Where("id=? AND tenant_id=?", kbID, home)
	if lock {
		kbQuery = kbQuery.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := kbQuery.Take(&kb).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, access.ErrForbidden
		}
		return nil, err
	}
	var privateOwner string
	if err := tx.Table("feishu_private_kbs").Select("owner_id").Where("kb_id=?", kbID).
		Limit(1).Scan(&privateOwner).Error; err != nil {
		return nil, err
	}
	if privateOwner != "" && privateOwner != ownerID {
		return nil, personalKBErr(assetlifecycle.KBReasonOtherPrivateOwner)
	}
	if kb.IsTemporary || (kb.Type != "" && kb.Type != types.KnowledgeBaseTypeDocument) {
		return nil, personalKBErr(assetlifecycle.KBReasonUnsupportedKBType)
	}
	if kb.CreatorID != ownerID {
		return nil, personalKBErr(assetlifecycle.KBReasonNotKBCreator)
	}
	// A single-member home tenant can still have additional active knowledge
	// bases; requiring every live KB to be creator-owned prevents an active
	// container from silently becoming an organization-like workspace.
	var foreignKBs int64
	if err := tx.Table("knowledge_bases").
		Where("tenant_id=? AND deleted_at IS NULL AND id<>? AND COALESCE(creator_id,'')<>?", home, kb.ID, ownerID).
		Count(&foreignKBs).Error; err != nil {
		return nil, err
	}
	if foreignKBs != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonNotSolePersonalOwner)
	}
	if !allowDeleted && kb.DeletedAt != nil {
		return nil, journal.ErrConflict
	}
	if allowDeleted && kb.DeletedAt == nil {
		return nil, journal.ErrConflict
	}
	var shareCount, agentShareCount int64
	if err := tx.Table("kb_shares").Where("knowledge_base_id=?", kb.ID).Count(&shareCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("agent_shares").Where("source_tenant_id=?", home).Count(&agentShareCount).Error; err != nil {
		return nil, err
	}
	var sharingApprovalCount int64
	if err := tx.Table("feishu_sharing_approvals").Where("kb_id=?", kb.ID).
		Count(&sharingApprovalCount).Error; err != nil {
		return nil, err
	}
	if shareCount != 0 || agentShareCount != 0 || sharingApprovalCount != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonSharedKBOrAgent)
	}
	var endpointRows []struct {
		Raw string `gorm:"column:knowledge_base_ids"`
	}
	if err := tx.Raw(
		"SELECT CAST(knowledge_base_ids AS TEXT) AS knowledge_base_ids FROM mcp_endpoints WHERE tenant_id=?",
		home).Scan(&endpointRows).Error; err != nil {
		return nil, err
	}
	for _, endpoint := range endpointRows {
		if strings.TrimSpace(endpoint.Raw) == "" {
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		var ids []string
		if json.Unmarshal([]byte(endpoint.Raw), &ids) != nil {
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		if len(ids) == 0 {
			// An empty list represents every workspace KB for MCP endpoints.
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		for _, id := range ids {
			if id == kb.ID {
				return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
			}
		}
	}
	var channels []struct {
		AgentID string
	}
	if err := tx.Table("embed_channels").Select("agent_id").
		Where("tenant_id=?", home).Find(&channels).Error; err != nil {
		return nil, err
	}
	for _, channel := range channels {
		// An embed channel without a restricted agent exposes workspace KBs.
		var agentCfg struct {
			KBSelectionMode string   `json:"kb_selection_mode"`
			KnowledgeBases  []string `json:"knowledge_bases"`
		}
		var agentJSON types.JSON
		if types.IsBuiltinAgentID(channel.AgentID) || strings.HasPrefix(channel.AgentID, "builtin-") ||
			strings.TrimSpace(channel.AgentID) == "" {
			// Built-in quick/smart agents default to all workspace knowledge.
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		if err := tx.Table("custom_agents").Select("config").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", channel.AgentID, home).
			Take(&agentJSON).Error; err != nil {
			// A dangling channel cannot prove its KB scope; fail closed.
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
			}
			return nil, err
		}
		if len(agentJSON) == 0 || json.Unmarshal(agentJSON, &agentCfg) != nil {
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		if agentCfg.KBSelectionMode == "all" ||
			(agentCfg.KBSelectionMode != "none" && len(agentCfg.KnowledgeBases) == 0) {
			return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
		}
		for _, id := range agentCfg.KnowledgeBases {
			if id == kb.ID {
				return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
			}
		}
	}
	var agents []struct {
		ID     string
		Config types.JSON
	}
	if err := tx.Table("custom_agents").Select("id,config").
		Where("tenant_id=? AND deleted_at IS NULL", home).Find(&agents).Error; err != nil {
		return nil, err
	}
	for _, agent := range agents {
		var cfg struct {
			KnowledgeBases  []string `json:"knowledge_bases"`
			KBSelectionMode string   `json:"kb_selection_mode"`
		}
		if len(agent.Config) > 0 && json.Unmarshal(agent.Config, &cfg) == nil {
			for _, id := range cfg.KnowledgeBases {
				if id == kb.ID {
					return nil, personalKBErr(assetlifecycle.KBReasonSharedKBOrAgent)
				}
			}
		}
	}
	var portalCount, publicationPolicyCount, spacePolicyCount, knowledgePolicyCount int64
	if err := tx.Table("tenant_portal_configs").
		Where("tenant_id=? AND (status IN ('published','archived') OR published_at IS NOT NULL)", home).
		Count(&portalCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("kb_publication_policies").Where("knowledge_base_id=?", kb.ID).
		Count(&publicationPolicyCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("enterprise_space_policies").Where("tenant_id=?", home).
		Count(&spacePolicyCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("knowledge_access_policies").
		Where("knowledge_id IN (SELECT id FROM knowledges WHERE tenant_id=? AND knowledge_base_id=?)",
			home, kb.ID).Count(&knowledgePolicyCount).Error; err != nil {
		return nil, err
	}
	if portalCount != 0 || publicationPolicyCount != 0 || spacePolicyCount != 0 || knowledgePolicyCount != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonPublishedOrPolicyBound)
	}
	var sourceCount, legacySourceCount, personalImportCount int64
	if err := tx.Table("data_sources").Where("tenant_id=? AND knowledge_base_id=?", home, kb.ID).
		Count(&sourceCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("feishu_legacy_resources").
		Where("tenant_id=? AND knowledge_base_id=?", home, kb.ID).
		Count(&legacySourceCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("feishu_personal_imports").Where("kb_id=?", kb.ID).
		Count(&personalImportCount).Error; err != nil {
		return nil, err
	}
	if sourceCount != 0 || legacySourceCount != 0 || personalImportCount != 0 {
		return nil, personalKBErr(assetlifecycle.KBReasonManagedOrProtectedSource)
	}
	var corePolicy struct {
		Settings      string
		CoreProtected bool
	}
	err := tx.Table("knowledge_asset_policies").Select("settings,core_protected").
		Where("tenant_id=? AND knowledge_base_id=?", home, kb.ID).Take(&corePolicy).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil {
		var p assetlifecycle.Policy
		if json.Unmarshal([]byte(corePolicy.Settings), &p) != nil || p.Validate() != nil || corePolicy.CoreProtected {
			return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
		}
	}
	var rows []struct {
		ID           string
		UpdatedAt    time.Time
		FilePath     string
		FileHash     string
		ParseStatus  string
		PendingTasks int
		EnableStatus string
		Metadata     types.JSON
		Channel      string
	}
	// Raw SQL deliberately bypasses the read-visibility GORM plugin: this is an
	// administrative qualification read over retained rows, and every lifecycle
	// or parse status must be observed rather than filtered out as invisible.
	docSQL := "SELECT id,updated_at,file_path,file_hash,parse_status,pending_subtasks_count AS pending_tasks," +
		"enable_status,metadata,channel " +
		"FROM knowledges WHERE tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL ORDER BY id"
	if lock && tx.Name() == "postgres" {
		docSQL += " FOR UPDATE"
	}
	if err := tx.Raw(docSQL, home, kb.ID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if allowDeleted {
		if len(rows) != 0 {
			return nil, personalKBErr(assetlifecycle.KBReasonLifecycleConflict)
		}
	} else if len(rows) > 200 {
		return nil, personalKBErr(assetlifecycle.KBReasonDocumentLimitExceeded)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	lifecycleState := map[string]struct {
		State   string
		Version int64
	}{}
	if len(ids) > 0 {
		var lives []struct {
			KnowledgeID string
			State       string
			Version     int64
		}
		lifeQuery := tx.Table("knowledge_asset_lifecycles").Select("knowledge_id,state,version").
			Where("tenant_id=? AND knowledge_id IN ?", home, ids)
		if lock && tx.Name() == "postgres" {
			lifeQuery = lifeQuery.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := lifeQuery.Find(&lives).Error; err != nil {
			return nil, err
		}
		for _, life := range lives {
			lifecycleState[life.KnowledgeID] = struct {
				State   string
				Version int64
			}{life.State, life.Version}
		}
	}
	documents := make([]personalKBDocument, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			return nil, journal.ErrConflict
		}
		if row.ParseStatus == types.ParseStatusDeleting {
			return nil, personalKBErr(assetlifecycle.KBReasonDeletingInProgress)
		}
		// The immutable container recovery snapshot restores only documents that
		// completed parsing with no pending subtasks. Reject non-restorable rows
		// before any deletion commits so a retained container can always restore.
		if row.ParseStatus != types.ParseStatusCompleted || row.PendingTasks != 0 {
			return nil, personalKBErr(assetlifecycle.KBReasonDocumentNotRecoverable)
		}
		life, exists := lifecycleState[row.ID]
		if exists && (life.State == "" || life.State != string(assetlifecycle.Active)) {
			return nil, personalKBErr(assetlifecycle.KBReasonLifecycleConflict)
		}
		version := int64(0)
		if exists {
			version = life.Version
		}
		metadata, err := personalKBMetadataMap(row.Metadata)
		if err != nil {
			return nil, personalKBErr(assetlifecycle.KBReasonManagedOrProtectedSource)
		}
		if personalKBString(metadata["datasource_id"]) != "" || personalKBString(metadata["external_id"]) != "" ||
			personalKBString(metadata["sink_external_id"]) != "" {
			return nil, personalKBErr(assetlifecycle.KBReasonManagedOrProtectedSource)
		}
		if submitter, exists := metadata["submitter"]; exists && submitter != nil {
			switch value := submitter.(type) {
			case map[string]any:
				if userID := personalKBString(value["user_id"]); userID != "" && userID != ownerID {
					return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
				}
			case map[string]string:
				if userID := value["user_id"]; userID != "" && userID != ownerID {
					return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
				}
			default:
				return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
			}
		}
		var historicalOwner int64
		if err := tx.Table("knowledge_historical_attributions").
			Where("tenant_id=? AND knowledge_id=? AND user_id<>?", home, row.ID, ownerID).
			Count(&historicalOwner).Error; err != nil {
			return nil, err
		}
		if historicalOwner != 0 {
			return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
		}
		switch row.Channel {
		case "", types.ChannelWeb, types.ChannelAPI, types.ChannelBrowserExtension:
		default:
			return nil, personalKBErr(assetlifecycle.KBReasonManagedOrProtectedSource)
		}
		var approvedGrants int64
		if err := tx.Table("document_subject_grants").
			Where("knowledge_id=?", row.ID).Count(&approvedGrants).Error; err != nil {
			return nil, err
		}
		if approvedGrants != 0 {
			return nil, personalKBErr(assetlifecycle.KBReasonCoreProtectedOrOtherOwner)
		}
		documents = append(documents, personalKBDocument{
			ID: row.ID, Version: version, UpdatedAt: row.UpdatedAt,
			FilePath: row.FilePath, FileHash: row.FileHash,
			ParseStatus: row.ParseStatus, EnableStatus: row.EnableStatus,
			Metadata: append(types.JSON(nil), row.Metadata...), Channel: row.Channel,
		})
	}
	base := personalKBBase{
		TenantID: home, OwnerID: ownerID, KnowledgeBaseID: kb.ID,
		CreatorID: kb.CreatorID, Type: kb.Type, PrivateOwnerID: privateOwner,
	}
	baseDigest, err := personalKBHash(struct {
		Base      personalKBBase `json:"base"`
		KBUpdated time.Time      `json:"kb_updated_at"`
	}{base, kb.UpdatedAt})
	if err != nil {
		return nil, err
	}
	docsDigest, err := personalKBHash(documents)
	if err != nil {
		return nil, err
	}
	return &personalKBQualification{
		Base: base, KBUpdated: kb.UpdatedAt, Documents: documents,
		BaseDigest: baseDigest, DocsDigest: docsDigest,
		KnowledgeBaseID: kb.ID, TenantID: home, OwnerID: ownerID,
	}, nil
}

// qualifyPersonalKB authenticates the request principal as a live Web human.
// Personal MCP or other API keys are deliberately not accepted for container
// deletion/restoration.
func (s *AssetLifecycleService) qualifyPersonalKB(
	ctx context.Context, tx *gorm.DB, kbID string, lock, allowDeleted bool,
) (*personalKBQualification, error) {
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID == "" ||
		principal.ID != caller.UserID || caller.TenantID == 0 || types.IsSyntheticUserID(principal.ID) {
		return nil, access.ErrUnauthorized
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed {
		return nil, access.ErrForbidden
	}
	q, err := s.qualifyPersonalKBOwner(ctx, tx, principal.ID, kbID, lock, allowDeleted)
	if err != nil {
		return nil, err
	}
	if caller.TenantID != q.Base.TenantID {
		return nil, personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
	}
	return q, nil
}

// liveSystemAdmin verifies a real active system administrator, never an API
// key synthetic principal, for the enterprise restore window.
func livePersonalKBRestoreAdmin(ctx context.Context, tx *gorm.DB, lock bool) (string, bool, error) {
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID == "" ||
		principal.ID != caller.UserID || types.IsSyntheticUserID(principal.ID) {
		return "", false, access.ErrUnauthorized
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed {
		return "", false, access.ErrForbidden
	}
	var user struct {
		ID            string
		IsActive      bool
		IsSystemAdmin bool
	}
	userQuery := tx.Table("users").Select("id,is_active,is_system_admin").
		Where("id=? AND deleted_at IS NULL", principal.ID)
	if lock && tx.Name() == "postgres" {
		userQuery = userQuery.Clauses(clause.Locking{Strength: "SHARE"})
	}
	if err := userQuery.Take(&user).Error; err != nil {
		return "", false, access.ErrForbidden
	}
	return user.ID, user.IsActive && user.IsSystemAdmin, nil
}
