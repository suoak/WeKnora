package repository

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// LoadWebDocumentReadSnapshot projects one exact member/shared document. It is
// deliberately not a complete KB/space snapshot and conveys no public grant.
// Prepared material, private owner, epoch and canonical version checks remain
// the same primitives used by the existing aggregate snapshot path.
func (r *EnterpriseAccessRepository) LoadWebDocumentReadSnapshot(
	ctx context.Context, target *access.WebTextTarget, document string,
) (*types.EnterpriseReadSnapshot, error) {
	if document == "" || target == nil {
		return nil, access.ErrForbidden
	}
	ctx = access.WithoutPortalSnapshotReads(ctx)
	if err := target.CheckStore(ctx, r); err != nil {
		return nil, err
	}
	d := target.Descriptor()
	user := types.CallerFromContext(ctx).UserID
	snapshot := &types.EnterpriseReadSnapshot{UserID: user, TenantID: d.TenantID, KBID: d.ID}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := types.CheckPrivateKBRead(tx, "", d.ID); err != nil {
			return err
		}
		var account struct{ IsActive bool }
		q, material, err := prepareNativeEnabledMaterial(tx.Table("users").Select("is_active").
			Where("id=? AND deleted_at IS NULL", user), types.NativeEnabledUserActive)
		if err != nil {
			return err
		}
		if err = material.finish(q.Take(&account)); err != nil || !account.IsActive {
			if err != nil {
				return err
			}
			return access.ErrForbidden
		}
		snapshot.UserActive = true
		var anchor struct {
			TenantID    uint64
			Type        string
			IsTemporary bool
			Status      string
		}
		q, material, err = prepareNativeEnabledMaterial(tx.Table("knowledge_bases kb").
			Select("kb.tenant_id,kb.type,kb.is_temporary,pc.status").
			Joins("JOIN tenants t ON t.id=kb.tenant_id AND t.status='active' AND t.deleted_at IS NULL").
			Joins("LEFT JOIN tenant_portal_configs pc ON pc.tenant_id=t.id").
			Where("kb.id=? AND kb.tenant_id=? AND kb.deleted_at IS NULL", d.ID, d.TenantID),
			types.NativeEnabledSnapshotAnchor)
		if err != nil {
			return err
		}
		if err = material.finish(q.Take(&anchor)); err != nil {
			return err
		}
		if anchor.TenantID != d.TenantID || anchor.Type != "document" || anchor.IsTemporary {
			return access.ErrForbidden
		}
		snapshot.KBType, snapshot.TenantActive = anchor.Type, true
		q, material, err = prepareNativeEnabledMaterial(tx.Table("knowledges").
			Select("id,tenant_id,knowledge_base_id,type,parse_status,enable_status,channel").
			Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", document, d.TenantID, d.ID).
			Limit(2), types.NativeEnabledSnapshotDocuments)
		if err != nil {
			return err
		}
		if err = material.finish(q.Find(&snapshot.Documents)); err != nil {
			return err
		}
		if len(snapshot.Documents) != 1 {
			return access.ErrForbidden
		}
		// Ordinary membership uses an epoch fence. An explicit reviewed policy
		// additionally needs its canonical approval version, never an epoch hash
		// relabelled as a reviewed resource version.
		if err = populateDocumentSnapshotVersions(tx, snapshot.Documents, nil, true, 0, true); err != nil {
			return err
		}
		if !reflect.DeepEqual(snapshot.Documents[0].EnterprisePolicy, types.EnterprisePolicy{}) {
			return populateDocumentSnapshotVersions(tx, snapshot.Documents, nil, true, 512, false)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if err = target.CheckStore(ctx, r); err != nil {
		return nil, err
	}
	return snapshot, nil
}
