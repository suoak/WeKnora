package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

type assetSourceMaintenanceKey struct{}

// This capability is created only from an exact durable source continuation.
// A request cause, connector flag, system role or arbitrary sync Context cannot
// create it. Every consumption rechecks the current accepted source receipt.
type assetSourceMaintenance struct {
	tenant   uint64
	kb, id   string
	source   string
	external string
	check    func(*gorm.DB) error
}

func (l *AssetResourceAccessLoader) loadSourceMaintenance(ctx context.Context,
	op types.ResourceOperation, refs []access.ResourceRef, proof *assetSourceMaintenance,
) (*access.ResourceAccessBatch, error) {
	if proof == nil || proof.check == nil || op != types.ResourceArchive || len(refs) != 1 ||
		refs[0].TenantID != proof.tenant || refs[0].KBID != proof.kb || refs[0].KnowledgeID != proof.id {
		return nil, access.ErrForbidden
	}
	if err := proof.check(l.db.WithContext(ctx)); err != nil {
		return nil, err
	}
	var source struct{ ID, LegacyAccessState string }
	if err := l.db.WithContext(ctx).Table("data_sources").Select("id,legacy_access_state").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
			proof.source, proof.tenant, proof.kb).Take(&source).Error; err != nil {
		return nil, err
	}
	if source.LegacyAccessState == "revoked" {
		return nil, access.ErrForbidden
	}
	var row types.Knowledge
	if err := l.db.WithContext(ctx).Raw(`SELECT * FROM knowledges
WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`,
		proof.id, proof.tenant, proof.kb).Scan(&row).Error; err != nil {
		return nil, err
	}
	metadata := row.GetMetadata()
	if row.ID == "" || metadata["datasource_id"] != proof.source ||
		(metadata["external_id"] != proof.external && metadata["sink_external_id"] != proof.external) {
		return nil, access.ErrForbidden
	}
	var life struct {
		State   assetlifecycle.State
		Version int64
	}
	if err := l.db.WithContext(ctx).Raw(`SELECT COALESCE(a.state,'active') AS state,COALESCE(a.version,0) AS version
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id=? AND k.tenant_id=?`, row.ID, row.TenantID).Scan(&life).Error; err != nil {
		return nil, err
	}
	principal, _ := types.PrincipalFromContext(ctx)
	if principal.Type != types.PrincipalAPIPlatform || principal.ID != "source:"+proof.source ||
		types.CallerFromContext(ctx).TenantID != proof.tenant {
		return nil, access.ErrUnauthorized
	}
	return &access.ResourceAccessBatch{
		Caller: types.CallerFromContext(ctx), Principal: principal,
		Facts: []access.ResourceAccessFacts{{
			ResourceRef: refs[0], ACLMode: "inherit", BoundaryAllowed: true, BaseAllowed: true,
			DocumentAllowed: true, SourceAllowed: true, ProtectionAllowed: true,
			Lifecycle: life.State, ValidUntil: time.Now().UTC().Add(30 * time.Second),
			Versions: access.ResourceAccessVersions{
				Identity: assetFactVersion([]string{proof.source, proof.external}), Lifecycle: life.Version,
				Content: assetFactDigest([]any{row.ID, row.FileHash, row.FilePath, row.Metadata, row.UpdatedAt}),
			},
		}},
	}, nil
}

// RetainOrdinarySinkRevision replaces only the destructive cleanup at the end
// of an already accepted source publication. The new revision still promotes
// through the existing sink protocol and suppression checks.
func (s *knowledgeService) RetainOrdinarySinkRevision(ctx context.Context,
	receipt *types.OrdinarySinkReceipt,
) (bool, error) {
	if s.assets == nil {
		return false, nil
	}
	if receipt == nil || receipt.PreviousID == "" {
		return true, nil
	}
	accepted := *receipt
	if accepted.PreviousID == accepted.KnowledgeID {
		return true, access.ErrForbidden
	}
	proof := &assetSourceMaintenance{
		tenant: accepted.TenantID, kb: accepted.KnowledgeBaseID, id: accepted.PreviousID,
		source: accepted.DataSourceID, external: accepted.ExternalID,
		check: func(tx *gorm.DB) error {
			store, ok := repository.NewKnowledgeRepository(tx).(interfaces.OrdinarySinkRepository)
			if !ok {
				return access.ErrForbidden
			}
			if err := store.CheckOrdinarySink(tx.Statement.Context, &accepted); err != nil {
				return err
			}
			// Inspect only the immutable publication identity, not candidate body.
			var candidate types.Knowledge
			if err := tx.Raw(`SELECT id,tenant_id,knowledge_base_id,parse_status,file_hash,file_path,metadata
FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`,
				accepted.KnowledgeID, accepted.TenantID, accepted.KnowledgeBaseID).Scan(&candidate).Error; err != nil {
				return err
			}
			metadata := candidate.GetMetadata()
			if candidate.ID == "" || candidate.ParseStatus != types.ParseStatusCompleted ||
				metadata["datasource_id"] != accepted.DataSourceID ||
				metadata["sink_external_id"] != accepted.ExternalID ||
				metadata["sink_previous_id"] != accepted.PreviousID || metadata["sink_protocol"] != "ordinary-v1" {
				return access.ErrForbidden
			}
			var dispatch types.TaskPendingOp
			if err := tx.Where("tenant_id=? AND scope=? AND scope_id=?", accepted.TenantID,
				types.KnowledgeDispatchScope, accepted.KnowledgeID).Take(&dispatch).Error; err != nil {
				return err
			}
			var intent types.KnowledgeDispatch
			if err := json.Unmarshal(dispatch.Payload, &intent); err != nil {
				return err
			}
			if intent.Revision != candidate.FileHash || intent.Task.KnowledgeID != candidate.ID ||
				intent.Task.TenantID != accepted.TenantID || intent.Task.KnowledgeBaseID != accepted.KnowledgeBaseID ||
				(intent.Task.FilePath != "" && intent.Task.FilePath != candidate.FilePath) {
				return access.ErrForbidden
			}
			return nil
		},
	}
	return true, s.assets.retainSourceAsset(ctx, proof, assetlifecycle.RevisionReplaced,
		"revision:"+assetFactDigest(accepted)[:48])
}

func (s *knowledgeService) RetainOrdinarySourceDeletion(ctx context.Context, ds *types.DataSource,
	external, knowledge string,
) (bool, error) {
	if s.assets == nil {
		return false, nil
	}
	if ds == nil || external == "" || knowledge == "" {
		return true, access.ErrForbidden
	}
	bound := *ds
	proof := &assetSourceMaintenance{
		tenant: bound.TenantID, kb: bound.KnowledgeBaseID, id: knowledge,
		source: bound.ID, external: external,
		check: func(tx *gorm.DB) error {
			store, ok := repository.NewKnowledgeRepository(tx).(interface {
				CheckOrdinaryDeletionRetention(context.Context, *types.DataSource, string, string) error
			})
			if !ok {
				return access.ErrForbidden
			}
			return store.CheckOrdinaryDeletionRetention(tx.Statement.Context, &bound, external, knowledge)
		},
	}
	return true, s.assets.retainSourceAsset(ctx, proof, assetlifecycle.SourceDeleted,
		"source-delete:"+assetFactDigest([]any{bound.ID, external, knowledge})[:48])
}

func (s *AssetLifecycleService) retainSourceAsset(ctx context.Context, proof *assetSourceMaintenance,
	cause assetlifecycle.Cause, operation string,
) error {
	if proof == nil || (cause != assetlifecycle.RevisionReplaced && cause != assetlifecycle.SourceDeleted &&
		cause != assetlifecycle.SourceRevoked) {
		return access.ErrForbidden
	}
	// The source system is the execution subject. Do not turn a scheduled
	// connector into a synthetic employee or borrow a human's stale role.
	ctx = types.WithPrincipal(types.WithCaller(types.WithLegacyReadScope(ctx), types.Caller{TenantID: proof.tenant}),
		types.Principal{Type: types.PrincipalAPIPlatform, ID: "source:" + proof.source})
	ctx = context.WithValue(ctx, assetSourceMaintenanceKey{}, proof)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Existing source -> KB lock order, shared with source publication.
		if err := proof.check(tx); err != nil {
			return err
		}
		var previous recycle.TrashRecord
		err := tx.Where("tenant_id=? AND operation_id=? AND knowledge_id=?",
			proof.tenant, operation, proof.id).Take(&previous).Error
		if err == nil {
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var row types.Knowledge
		if err := tx.Raw("SELECT * FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=?",
			proof.id, proof.tenant, proof.kb).Scan(&row).Error; err != nil {
			return err
		}
		if row.ID == "" {
			return access.ErrForbidden
		}
		ref := access.ResourceRef{TenantID: proof.tenant, KBID: proof.kb, KnowledgeID: proof.id}
		grant, err := access.NewResourceAuthorizer(s.transactionLoader(tx)).AuthorizeBatch(ctx, types.ResourceArchive,
			[]access.ResourceRef{ref})
		if err != nil {
			return err
		}
		resources, err := s.protectAssetManifest(ctx, tx, grant, types.ResourceArchive, ref, row, nil)
		if err != nil {
			return err
		}
		metadata, err := captureAssetRecovery(tx, row)
		if err != nil {
			return err
		}
		recovery, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		audit, err := json.Marshal(grant.AuditSnapshot())
		if err != nil {
			return err
		}
		var version int64
		if err := tx.Raw(`SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles
WHERE tenant_id=? AND knowledge_id=?),0)`, proof.tenant, proof.id).Scan(&version).Error; err != nil {
			return err
		}
		if err := grant.Require(ctx, types.ResourceArchive, []access.ResourceRef{ref}); err != nil {
			return err
		}
		records, err := recycle.New(tx).Trash(ctx, recycle.TrashCommand{
			TenantID: proof.tenant, KBID: proof.kb, ActorID: "source:" + proof.source,
			OperationID: operation, Cause: cause,
			Items: []recycle.Selection{{
				ID: row.ID, Version: version, UpdatedAt: row.UpdatedAt, Resources: resources,
				RecoveryMetadata: recovery, PermissionSnapshot: audit,
			}},
		})
		if err != nil {
			return err
		}
		for _, record := range records {
			state := assetlifecycle.Trashed
			switch cause {
			case assetlifecycle.RevisionReplaced:
				state = assetlifecycle.Archived
			case assetlifecycle.SourceRevoked:
				state = assetlifecycle.Revoked
			}
			payload, err := json.Marshal(AssetOperationResult{
				KnowledgeID: record.KnowledgeID, RecordID: record.ID,
				State: state, Version: version + 1,
			})
			if err != nil {
				return err
			}
			if err := tx.Create(&types.TaskPendingOp{
				TenantID: record.TenantID, TaskType: assetCancellationTask,
				Scope: "knowledge_asset", ScopeID: record.KnowledgeID,
				Op: "verify_task_fence", DedupKey: record.ID, Payload: payload,
				EnqueuedAt: time.Now().UTC(),
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
