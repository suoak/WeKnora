package repository

import (
	"context"
	"database/sql"
	"reflect"
	"slices"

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
	facts, err := r.LoadWebDocumentReadFacts(ctx, target, document)
	if err != nil {
		return nil, err
	}
	return facts.Snapshot, nil
}

// LoadWebDocumentReadFacts keeps explicit subject grants in the same owned
// transaction as their canonical document/policy/version facts.
func (r *EnterpriseAccessRepository) LoadWebDocumentReadFacts(
	ctx context.Context, target *access.WebTextTarget, document string,
) (*access.WebDocumentReadFacts, error) {
	facts, err := r.LoadWebDocumentReadFactsBatch(ctx, target, []string{document})
	if err != nil {
		return nil, err
	}
	if facts[document] == nil {
		return nil, access.ErrForbidden
	}
	return facts[document], nil
}

// LoadWebDocumentReadFactsBatch projects at most64 exact owner-bound documents
// in one owned consistent-read transaction. Returned facts are rank prefilters,
// never a body grant or complete KB/space aggregate. Body stages revalidate.
func (r *EnterpriseAccessRepository) LoadWebDocumentReadFactsBatch(
	ctx context.Context, target *access.WebTextTarget, documents []string,
) (map[string]*access.WebDocumentReadFacts, error) {
	if target == nil || len(documents) == 0 || len(documents) > 64 {
		return nil, access.ErrForbidden
	}
	wanted := make(map[string]bool, len(documents))
	for _, id := range documents {
		if id == "" || wanted[id] {
			return nil, access.ErrForbidden
		}
		wanted[id] = true
	}
	ctx = access.WithoutPortalSnapshotReads(ctx)
	if err := target.CheckStore(ctx, r); err != nil {
		return nil, err
	}
	selection, err := target.Documents(ctx)
	if err != nil {
		return nil, err
	}
	if selection.Mode == access.WebDocumentsNone {
		return map[string]*access.WebDocumentReadFacts{}, nil
	}
	if selection.Mode == access.WebDocumentsSelected {
		selected := make([]string, 0, len(documents))
		for _, id := range documents {
			if slices.Contains(selection.IDs, id) {
				selected = append(selected, id)
			}
		}
		documents = selected
		if len(documents) == 0 {
			return map[string]*access.WebDocumentReadFacts{}, nil
		}
	}
	d := target.Descriptor()
	user := types.CallerFromContext(ctx).UserID
	snapshot := &types.EnterpriseReadSnapshot{UserID: user, TenantID: d.TenantID, KBID: d.ID}
	result := map[string]*access.WebDocumentReadFacts{}

	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
			Where("id IN ? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
				documents, d.TenantID, d.ID).
			Limit(len(documents)+1), types.NativeEnabledSnapshotDocuments)
		if err != nil {
			return err
		}
		if err = material.finish(q.Find(&snapshot.Documents)); err != nil {
			return err
		}
		if len(snapshot.Documents) > len(documents) {
			return access.ErrForbidden
		}
		// Ordinary membership uses an epoch fence. An explicit reviewed policy
		// additionally needs its canonical approval version, never an epoch hash
		// relabelled as a reviewed resource version.
		if err = populateDocumentSnapshotVersions(tx, snapshot.Documents, nil, true, 0, true); err != nil {
			return err
		}
		var reviewed []types.EnterpriseDocumentState
		for _, state := range snapshot.Documents {
			if !wanted[state.ID] || state.TenantID != d.TenantID || state.KnowledgeBaseID != d.ID {
				return access.ErrForbidden
			}
			if !reflect.DeepEqual(state.EnterprisePolicy, types.EnterprisePolicy{}) {
				reviewed = append(reviewed, state)
			}
		}
		if len(reviewed) > 0 {
			if err = populateDocumentSnapshotVersions(tx, reviewed, nil, true, 0, false); err != nil {
				return err
			}
			versions := map[string]types.EnterpriseDocumentState{}
			for _, state := range reviewed {
				versions[state.ID] = state
			}
			for i, state := range snapshot.Documents {
				if value, ok := versions[state.ID]; ok {
					snapshot.Documents[i] = value
				}
			}
		}
		for _, state := range snapshot.Documents {
			if result[state.ID] != nil {
				return access.ErrForbidden
			}
			single := *snapshot
			single.Documents = []types.EnterpriseDocumentState{state}
			result[state.ID] = &access.WebDocumentReadFacts{
				Snapshot: &single,
				Subjects: map[types.DocumentOperation]*types.DocumentSubjectGrant{},
			}
		}
		if len(reviewed) > 0 {
			var subjects []*types.DocumentSubjectGrant
			q, material, err = prepareNativeEnabledMaterial(tx.Table("document_subject_grants").
				Select("knowledge_id,user_id,operation,state,revision,resource_version").
				Where("knowledge_id IN ? AND user_id=? AND operation IN ?", documents, user,
					[]types.DocumentOperation{
						types.DocumentRead,
						types.DocumentSearch,
					}).
				Limit(len(documents)*2+1), types.NativeEnabledSubjectGrant)
			if err != nil {
				return err
			}
			if err = material.finish(q.Find(&subjects)); err != nil {
				return err
			}
			for _, grant := range subjects {
				facts := result[grant.KnowledgeID]
				if facts == nil || grant.UserID != user ||
					grant.Operation != types.DocumentRead &&
						grant.Operation != types.DocumentSearch || facts.Subjects[grant.Operation] != nil {
					return access.ErrForbidden
				}
				facts.Subjects[grant.Operation] = grant
			}
		}

		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if err = target.CheckStore(ctx, r); err != nil {
		return nil, err
	}
	return result, nil
}
