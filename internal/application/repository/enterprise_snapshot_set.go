package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// LoadPublishedDocumentReadSnapshots is a fresh, bounded set read, never an
// authority cache. Consumers must still run the original grant evaluators. It
// deliberately omits optional candidate incarnation stamps: this API is for a
// new output boundary, not for sharing candidate computations.
func (r *EnterpriseAccessRepository) LoadPublishedDocumentReadSnapshots(
	ctx context.Context, user string, key uint64, ids []string,
) (map[string]*types.EnterpriseReadSnapshot, error) {
	if r == nil || r.db == nil || user == "" || len(ids) > 128 {
		return nil, errors.New("invalid published snapshot set")
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" {
			return nil, errors.New("invalid published snapshot identity")
		}
		if !seen[id] {
			unique = append(unique, id)
			seen[id] = true
		}
	}
	out := make(map[string]*types.EnterpriseReadSnapshot, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Keep persisted private ownership guards, including their audit marks.
		// A set of metadata must never manufacture a source-read capability.
		for _, id := range unique {
			if err := types.CheckPrivateKBRead(tx, "", id); err != nil {
				return err
			}
		}
		var account struct{ IsActive bool }
		if err := tx.Table("users").Select("is_active").
			Where("id=? AND deleted_at IS NULL", user).Take(&account).Error; err != nil {
			return err
		}
		var credential struct {
			types.EnterpriseCredential
			CapabilitiesJSON string `gorm:"column:capabilities"`
		}
		if key != 0 {
			if err := tx.Table("tenant_api_keys").
				Select("id,owner_user_id,scope_type,capabilities,revoked_at,expires_at,full_access").
				Where("id=?", key).Take(&credential).Error; err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(credential.CapabilitiesJSON), &credential.Capabilities); err != nil {
				return err
			}
		}
		type anchor struct {
			ID          string
			TenantID    uint64
			Type        string
			IsTemporary bool
			Status      string
			UpdatedAt   time.Time
		}
		var anchors []anchor
		if err := tx.Table("knowledge_bases kb").
			Select("kb.id,kb.tenant_id,kb.type,kb.is_temporary,pc.status,kb.updated_at").
			Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.deleted_at IS NULL AND t.status='active'").
			Joins("LEFT JOIN tenant_portal_configs pc ON pc.tenant_id=t.id").
			Where("kb.id IN ? AND kb.deleted_at IS NULL", unique).Find(&anchors).Error; err != nil {
			return err
		}
		if len(anchors) != len(unique) {
			return gorm.ErrRecordNotFound
		}
		tenantIDs := []uint64{}
		tenantSeen := map[uint64]bool{}
		for _, a := range anchors {
			if !tenantSeen[a.TenantID] {
				tenantIDs = append(tenantIDs, a.TenantID)
				tenantSeen[a.TenantID] = true
			}
		}
		var tenants []struct {
			ID        uint64
			UpdatedAt time.Time
		}
		if err := tx.Table("tenants").Select("id,updated_at").
			Where("id IN ? AND deleted_at IS NULL AND status='active'", tenantIDs).Find(&tenants).Error; err != nil {
			return err
		}
		tenantVersions := map[uint64]string{}
		for _, t := range tenants {
			target := types.EnterprisePolicyTarget{Kind: "space", ID: strconv.FormatUint(t.ID, 10)}
			v, err := publishedParentVersion(target, t.ID, "", t.UpdatedAt, nil)
			if err != nil {
				return err
			}
			tenantVersions[t.ID] = v
		}
		var spaces []struct {
			TenantID uint64
			types.EnterprisePolicy
		}
		if err := tx.Table("enterprise_space_policies").
			Where("tenant_id IN ?", tenantIDs).Find(&spaces).Error; err != nil {
			return err
		}
		spacePolicies := map[uint64]types.EnterprisePolicy{}
		for _, p := range spaces {
			spacePolicies[p.TenantID] = p.EnterprisePolicy
		}
		var kbs []struct {
			KnowledgeBaseID string
			types.EnterprisePolicy
		}
		if err := tx.Table("kb_publication_policies").
			Where("knowledge_base_id IN ?", unique).Find(&kbs).Error; err != nil {
			return err
		}
		kbPolicies := map[string]types.EnterprisePolicy{}
		for _, p := range kbs {
			kbPolicies[p.KnowledgeBaseID] = p.EnterprisePolicy
		}
		var docs []types.EnterpriseDocumentState
		// A hard resource budget fails closed; it never silently drops a KB or
		// document. This cap is independent of retrieval TopK.
		if err := tx.Table("knowledges").
			Select("id,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel").
			Where("knowledge_base_id IN ? AND deleted_at IS NULL", unique).
			Order("knowledge_base_id,id").Limit(16385).Find(&docs).Error; err != nil {
			return err
		}
		if len(docs) > 16384 {
			return access.ErrPortalSetProofCapacity
		}
		// Preserve each existing per-KB limit as well as the set memory bound.
		for _, a := range anchors {
			ownedCredential := credential.EnterpriseCredential
			ownedCredential.OwnerUserID = copySnapshotSetPointer(ownedCredential.OwnerUserID)
			ownedCredential.RevokedAt = copySnapshotSetPointer(ownedCredential.RevokedAt)
			ownedCredential.ExpiresAt = copySnapshotSetPointer(ownedCredential.ExpiresAt)
			ownedCredential.Capabilities = append(ownedCredential.Capabilities[:0:0], ownedCredential.Capabilities...)
			s := &types.EnterpriseReadSnapshot{
				UserID: user, UserActive: account.IsActive, Credential: ownedCredential,
				TenantID: a.TenantID, TenantActive: true, PortalPublished: a.Status == "published",
				KBID: a.ID, KBType: a.Type, KBTemporary: a.IsTemporary,
				Space: copySnapshotSetPolicy(spacePolicies[a.TenantID]), KB: copySnapshotSetPolicy(kbPolicies[a.ID]),
			}
			s.Documents = []types.EnterpriseDocumentState{}
			s.PortalPublicBlocked = types.ExplicitPortalPublicBlock(s.KB) || types.ExplicitPortalPublicBlock(s.Space)
			out[a.ID] = s
		}
		// Version calculation is already a bounded set primitive. At most eight
		// 2048-document batches; trigger coverage and epochs are read live.
		for start := 0; start < len(docs); start += 2048 {
			part := docs[start:min(start+2048, len(docs))]
			if err := populateDocumentSnapshotVersions(tx, part, r.versions, true, 0, true); err != nil {
				return err
			}
		}
		if len(docs) == 0 {
			if err := checkDocumentEpochCoverage(tx); err != nil {
				return err
			}
		}
		children := map[string][]map[string]interface{}{}
		for _, a := range anchors {
			children[a.ID] = []map[string]interface{}{}
		}
		// Match resourceVersion's driver-native map representation exactly.
		var childRows []map[string]interface{}
		if err := tx.Table("knowledges").Select("id,tenant_id,knowledge_base_id").
			Where("knowledge_base_id IN ? AND deleted_at IS NULL", unique).
			Order("knowledge_base_id,id").Find(&childRows).Error; err != nil {
			return err
		}
		for _, row := range childRows {
			kb, ok := row["knowledge_base_id"].(string)
			if !ok {
				return errors.New("invalid published snapshot owner")
			}
			delete(row, "knowledge_base_id")
			children[kb] = append(children[kb], row)
		}
		for _, d := range docs {
			s := out[d.KnowledgeBaseID]
			if s == nil || s.TenantID != d.TenantID {
				return errors.New("published snapshot document isolation violation")
			}
			s.Documents = append(s.Documents, d)
			if len(s.Documents) > 2048 {
				return errors.New("document snapshot resource budget exceeded: HOLD")
			}
		}
		for _, a := range anchors {
			s := out[a.ID]
			// The legacy parent hash excludes temporary KBs even though their
			// anchor exists. Preserve that original HOLD behavior.
			if a.IsTemporary {
				return gorm.ErrRecordNotFound
			}
			version, err := publishedParentVersion(
				types.EnterprisePolicyTarget{Kind: "kb", ID: a.ID}, a.TenantID, a.ID, a.UpdatedAt, children[a.ID],
			)
			if err != nil {
				return err
			}
			spaceVersion := tenantVersions[a.TenantID]
			if spaceVersion == "" {
				return errors.New("resource version unavailable")
			}
			if s.Space.ResourceVersion != spaceVersion {
				s.Space.State = types.EnterprisePolicyPending
			}
			if s.KB.ResourceVersion != version {
				s.KB.State = types.EnterprisePolicyPending
			}
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func copySnapshotSetPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func copySnapshotSetPolicy(value types.EnterprisePolicy) types.EnterprisePolicy {
	value.ReviewedBy = copySnapshotSetPointer(value.ReviewedBy)
	value.ReviewedAt = copySnapshotSetPointer(value.ReviewedAt)
	return value
}

func publishedParentVersion(
	target types.EnterprisePolicyTarget, tenant uint64, kb string, updated time.Time, children []map[string]interface{},
) (string, error) {
	if tenant == 0 || updated.IsZero() {
		return "", errors.New("resource version unavailable")
	}
	row := struct {
		TenantID  uint64
		KBID      string
		UpdatedAt time.Time
	}{tenant, kb, updated}
	epoch := struct {
		Generation  int64
		Incarnation string
	}{}
	encoded, err := json.Marshal(struct {
		Target   types.EnterprisePolicyTarget
		Row      interface{}
		Children interface{}
		Epoch    interface{}
	}{target, row, children, epoch})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
