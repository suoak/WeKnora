package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// readSnapshotModeOnOwnedTx performs the existing snapshot reads on an already
// opened transaction. It owns no transaction lifecycle: the caller keeps
// commit/rollback authority, and this helper attests no transaction ownership.
func (r *EnterpriseAccessRepository) readSnapshotModeOnOwnedTx(
	ctx context.Context, tx *gorm.DB, userID string, keyID uint64, kbID string, publicOnly, published bool,
) (*types.EnterpriseReadSnapshot, error) {
	s := &types.EnterpriseReadSnapshot{UserID: userID, KBID: kbID}
	if err := types.CheckPrivateKBRead(tx, "", kbID); err != nil {
		return nil, err
	}
	stamped := published && tx.Name() == "postgres" && access.PortalCandidateVersionsRequested(ctx)
	var user struct {
		IsActive       bool
		CandidateEpoch string
	}
	userColumns := "is_active"
	if stamped {
		userColumns += ", xmin::text AS candidate_epoch"
	}
	userQuery, userMaterial, err := prepareNativeEnabledMaterial(tx.Table("users").Select(userColumns).
		Where("id = ? AND deleted_at IS NULL", userID), types.NativeEnabledUserActive)
	if err != nil {
		return nil, err
	}
	if err := userMaterial.finish(userQuery.Take(&user)); err != nil {
		return nil, err
	}
	s.UserActive = user.IsActive
	var credential struct {
		types.EnterpriseCredential
		CapabilitiesJSON string `gorm:"column:capabilities"`
		CandidateEpoch   string
	}
	if keyID != 0 {
		columns := "id, owner_user_id, scope_type, capabilities, revoked_at, expires_at, full_access"
		if stamped {
			columns += `, concat_ws(':',xmin::text,
 ARRAY(SELECT s.id::text || '/' || s.xmin::text FROM api_key_tenant_scopes s
 WHERE s.api_key_id=tenant_api_keys.id ORDER BY s.id)::text,
 ARRAY(SELECT s.id::text || '/' || s.xmin::text FROM api_key_kb_scopes s
 WHERE s.api_key_id=tenant_api_keys.id ORDER BY s.id)::text) AS candidate_epoch`
		}
		credentialQuery, credentialMaterial, err := prepareNativeEnabledMaterial(tx.Table("tenant_api_keys").Select(columns).
			Where("id = ?", keyID), types.NativeEnabledCredential)
		if err != nil {
			return nil, err
		}
		if err := credentialMaterial.finish(credentialQuery.Take(&credential)); err != nil {
			return nil, err
		}
		// SQLite TEXT and PostgreSQL JSONB must both be parsed strictly. The
		// legacy StringArray scanner ignores non-byte driver values.
		s.Credential = credential.EnterpriseCredential
		if err := json.Unmarshal([]byte(credential.CapabilitiesJSON), &s.Credential.Capabilities); err != nil {
			return nil, err
		}
	} else if publicOnly {
		return nil, errors.New("public key required")
	}
	var anchor struct {
		TenantID       uint64
		Type           string
		IsTemporary    bool
		Status         string
		CandidateEpoch string
	}
	anchorColumns := "kb.tenant_id, kb.type, kb.is_temporary, pc.status"
	var anchorArgs []any
	if stamped {
		// Physical incarnations are read in this same repeatable-read snapshot.
		// No updated_at approximation, authority cache or schema change.
		anchorColumns += `, concat_ws(':', kb.xmin::text,t.xmin::text,pc.xmin::text,
 (SELECT m.xmin::text FROM models m WHERE m.id=kb.embedding_model_id),
 ARRAY(SELECT m.id::text || '/' || m.xmin::text FROM tenant_members m WHERE m.user_id=? ORDER BY m.id)::text,
 ARRAY(SELECT p.owner_id || '/' || p.xmin::text FROM feishu_private_kbs p
 WHERE p.kb_id=kb.id ORDER BY p.owner_id)::text,
 ARRAY(SELECT p.id || '/' || p.xmin::text FROM kb_shares p WHERE p.knowledge_base_id=kb.id ORDER BY p.id)::text,
 ARRAY(SELECT p.id || '/' || p.xmin::text FROM organization_tenant_members p
 WHERE p.tenant_id IN(SELECT m.tenant_id FROM tenant_members m WHERE m.user_id=?) ORDER BY p.id)::text,
 ARRAY(SELECT p.id || '/' || p.xmin::text FROM organizations p WHERE p.id IN
 (SELECT q.organization_id FROM kb_shares q WHERE q.knowledge_base_id=kb.id) ORDER BY p.id)::text,
 ARRAY(SELECT p.id::text || '/' || p.xmin::text FROM data_sources p
 WHERE p.knowledge_base_id=kb.id ORDER BY p.id)::text,
 ARRAY(SELECT p.id::text || '/' || p.xmin::text FROM feishu_legacy_resources p
 WHERE p.knowledge_base_id=kb.id ORDER BY p.id)::text
 ) AS candidate_epoch`
		anchorArgs = append(anchorArgs, userID, userID)
	}
	anchorQuery, anchorMaterial, err := prepareNativeEnabledMaterial(tx.Table("knowledge_bases kb").Select(anchorColumns, anchorArgs...).
		Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
		Joins("LEFT JOIN tenant_portal_configs pc ON pc.tenant_id=t.id").
		Where("kb.id=? AND kb.deleted_at IS NULL", kbID), types.NativeEnabledSnapshotAnchor)
	if err != nil {
		return nil, err
	}
	if err := anchorMaterial.finish(anchorQuery.Take(&anchor)); err != nil {
		return nil, err
	}
	s.TenantID, s.KBType, s.KBTemporary, s.TenantActive, s.PortalPublished = anchor.TenantID, anchor.Type, anchor.IsTemporary, true, anchor.Status == "published"
	if stamped && user.CandidateEpoch != "" && credential.CandidateEpoch != "" && anchor.CandidateEpoch != "" {
		s.CandidateEpoch = user.CandidateEpoch + ":" + credential.CandidateEpoch + ":" + anchor.CandidateEpoch
	}
	s.Space, err = loadEnterprisePolicy(tx, types.EnterprisePolicyTarget{Kind: "space", ID: strconv.FormatUint(s.TenantID, 10)}, false)
	if err != nil {
		return nil, err
	}
	s.KB, err = loadEnterprisePolicy(tx, types.EnterprisePolicyTarget{Kind: "kb", ID: kbID}, false)
	if err != nil {
		return nil, err
	}
	s.PortalPublicBlocked = types.ExplicitPortalPublicBlock(s.KB) || types.ExplicitPortalPublicBlock(s.Space)
	spaceVersion, _, err := resourceVersion(tx, types.EnterprisePolicyTarget{Kind: "space", ID: strconv.FormatUint(s.TenantID, 10)})
	if err != nil {
		return nil, err
	}
	kbVersion, _, err := resourceVersion(tx, types.EnterprisePolicyTarget{Kind: "kb", ID: kbID})
	if err != nil {
		return nil, err
	}
	if s.Space.ResourceVersion != spaceVersion || s.KB.ResourceVersion != kbVersion {
		if publicOnly {
			return nil, fmt.Errorf("%w: resource changed since review", types.ErrEnterprisePolicyConflict)
		}
		if s.Space.ResourceVersion != spaceVersion {
			s.Space.State = types.EnterprisePolicyPending
		}
		if s.KB.ResourceVersion != kbVersion {
			s.KB.State = types.EnterprisePolicyPending
		}
	}
	documentQuery, documentMaterial, err := prepareNativeEnabledMaterial(tx.Table("knowledges").Select("id,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel").Where("knowledge_base_id=? AND deleted_at IS NULL", kbID).Order("id"), types.NativeEnabledSnapshotDocuments)
	if err != nil {
		return nil, err
	}
	if err := documentMaterial.finish(documentQuery.Find(&s.Documents)); err != nil {
		return nil, err
	}
	if err := populateDocumentSnapshotVersions(tx, s.Documents, r.versions, true, 0, published); err != nil {
		return nil, err
	}

	return s, nil
}
