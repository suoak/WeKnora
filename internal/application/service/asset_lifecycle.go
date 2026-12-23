package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrInvalidAssetRequest rejects malformed lifecycle commands.
var ErrInvalidAssetRequest = errors.New("invalid knowledge asset request")

// AssetLifecycleService orchestrates recoverable deletion using current authority.
type AssetLifecycleService struct {
	db        *gorm.DB
	access    *AssetResourceAccessLoader
	tenants   interfaces.TenantRepository
	inspector interfaces.TaskInspector
	task      interfaces.TaskEnqueuer
}

// NewAssetLifecycleService composes retention, authorization and asynchronous work.
func NewAssetLifecycleService(db *gorm.DB, loader *AssetResourceAccessLoader,
	tenants interfaces.TenantRepository, inspector interfaces.TaskInspector, task interfaces.TaskEnqueuer,
) *AssetLifecycleService {
	return &AssetLifecycleService{db: db, access: loader, tenants: tenants, inspector: inspector, task: task}
}

// AssetTrashRequest carries identifiers and concurrency preconditions, never authority.
type AssetTrashRequest struct {
	IDs              []string         `json:"ids"`
	KnowledgeBaseID  string           `json:"knowledge_base_id,omitempty"`
	Reason           string           `json:"reason"`
	OperationID      string           `json:"operation_id"`
	ExpectedVersions map[string]int64 `json:"expected_versions,omitempty"`
}

// AssetRestoreRequest restores retained records to their original locations.
type AssetRestoreRequest struct {
	RecordIDs        []string         `json:"record_ids"`
	OperationID      string           `json:"operation_id"`
	ExpectedVersions map[string]int64 `json:"expected_versions,omitempty"`
}

// AssetOperationResult reports the committed resource lifecycle version.
type AssetOperationResult struct {
	KnowledgeID string               `json:"knowledge_id"`
	RecordID    string               `json:"record_id"`
	State       assetlifecycle.State `json:"state"`
	Version     int64                `json:"version"`
}

type assetRecoveryMetadata struct {
	ModelID            string               `json:"model_id"`
	ModelDigest        string               `json:"model_digest"`
	ModelDigestVersion int                  `json:"model_digest_version,omitempty"`
	ModelUsable        bool                 `json:"model_usable"`
	LegacyModelDigest  string               `json:"-"`
	ChunkDigest        string               `json:"chunk_digest"`
	ChunkCount         int                  `json:"chunk_count"`
	ParseStatus        string               `json:"parse_status"`
	PendingSubtasks    int                  `json:"pending_subtasks,omitempty"`
	FolderPath         string               `json:"folder_path"`
	Tags               []types.KnowledgeTag `json:"tags"`
	IndexingHash       string               `json:"indexing_hash"`
}

func assetOperationID(id string) (string, error) {
	if id == "" {
		return uuid.NewString(), nil
	}
	if len(id) > 64 || strings.ContainsAny(id, "\r\n\x00") {
		return "", ErrInvalidAssetRequest
	}
	return id, nil
}

func (s *AssetLifecycleService) transactionLoader(tx *gorm.DB) *AssetResourceAccessLoader {
	loader := *s.access
	loader.db = tx
	loader.keys = repository.NewTenantAPIKeyRepository(tx)
	return &loader
}

func assetDocumentRows(tx *gorm.DB, ids []string) ([]types.Knowledge, error) {
	var rows []types.Knowledge
	err := tx.Raw("SELECT * FROM knowledges WHERE id IN ? ORDER BY knowledge_base_id,id", ids).Scan(&rows).Error
	if err == nil && len(rows) != len(ids) {
		err = access.ErrForbidden
	}
	return rows, err
}

func assetResourceRefs(rows []types.Knowledge) []access.ResourceRef {
	refs := make([]access.ResourceRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, access.ResourceRef{
			TenantID: row.TenantID,
			KBID:     row.KnowledgeBaseID, KnowledgeID: row.ID,
		})
	}
	return refs
}

// assetTrashRecordCredential reads the server-produced authorization evidence
// persisted inside a trash record snapshot. It reports the credential that
// actually authorized the original commit; absent evidence means unkeyed.
func assetTrashRecordCredential(snapshot string) (uint64, string) {
	if snapshot == "" {
		return 0, ""
	}
	var stored struct {
		PermissionSnapshot struct {
			CredentialKeyID     uint64 `json:"credential_key_id"`
			CredentialScopeType string `json:"credential_scope_type"`
		} `json:"permission_snapshot"`
	}
	if err := json.Unmarshal([]byte(snapshot), &stored); err != nil {
		return 0, ""
	}
	return stored.PermissionSnapshot.CredentialKeyID, stored.PermissionSnapshot.CredentialScopeType
}

// Trash commits resource protection, recovery metadata, suppression and audit
// before any cancellation/derived-work side effects. No physical delete runs.
func (s *AssetLifecycleService) Trash(ctx context.Context, request AssetTrashRequest) ([]AssetOperationResult, error) {
	ids, err := writeResourceIDs(request.IDs)
	if err != nil || len(ids) == 0 || len(ids) > access.MaxResourceAuthorizationBatch || len(request.Reason) > 2048 {
		return nil, ErrInvalidAssetRequest
	}
	keyScope, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	keyedPersonal := keyed && keyScope.ScopeType == types.APIKeyScopeUserMCP
	if keyedPersonal {
		// API-key document deletion is an explicit personal delete_content
		// grant: only one document per operation, a real user_mcp credential,
		// and an explicit client operation identifier bound to the payload.
		if keyScope.KeyID == 0 || keyScope.FullAccess ||
			!keyScope.HasCapability(types.APIKeyCapabilityDeleteContent) {
			return nil, access.ErrForbidden
		}
		if len(ids) != 1 || strings.TrimSpace(request.OperationID) == "" {
			return nil, ErrInvalidAssetRequest
		}
	}
	operation, err := assetOperationID(request.OperationID)
	if err != nil {
		return nil, err
	}
	ctx = types.WithLegacyReadScope(ctx)
	var results []AssetOperationResult
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var previous []recycle.TrashRecord
		if err := tx.Where("operation_id=? AND actor_id=?", operation,
			types.CallerFromContext(ctx).UserID).Order("knowledge_id").Find(&previous).Error; err != nil {
			return err
		}
		rows, err := assetDocumentRows(tx, ids)
		if err != nil {
			return err
		}
		// A retry may now observe the document already marked trashed by the
		// operation it is replaying; the persisted operation record plus fresh
		// authority checks below decide replay, so do not publish before locks.
		// Fresh operations still have their rows loaded (including prior
		// visibility) before the serialization lock below.
		if request.KnowledgeBaseID != "" {
			for _, row := range rows {
				if row.KnowledgeBaseID != request.KnowledgeBaseID {
					return access.ErrForbidden
				}
			}
		}
		refs := assetResourceRefs(rows)
		// replay validates a persisted operation record against the current
		// actor, credential, payload and authority once this transaction holds
		// the serialization locks. Any concurrent identical request therefore
		// replays the committed record instead of attempting a fresh trash on
		// a now-trashed document.
		replay := func(previous []recycle.TrashRecord) ([]AssetOperationResult, bool, error) {
			if len(previous) == 0 {
				return nil, false, nil
			}
			if len(previous) != len(ids) {
				return nil, false, journal.ErrReplayMismatch
			}
			if _, err := access.NewResourceAuthorizer(s.transactionLoader(tx)).
				AuthorizeBatch(ctx, types.ResourceInspectAsset, refs); err != nil {
				return nil, false, err
			}
			wanted := make(map[string]bool, len(ids))
			for _, id := range ids {
				wanted[id] = true
			}
			replayed := make([]AssetOperationResult, 0, len(previous))
			for _, record := range previous {
				if !wanted[record.KnowledgeID] || record.Reason != strings.TrimSpace(request.Reason) {
					return nil, false, journal.ErrReplayMismatch
				}
				// An operation id is bound to the server-authenticated actor and
				// credential: another key (or an unkeyed web call) must conflict
				// instead of receiving this record's previous result.
				recordKeyID, recordScopeType := assetTrashRecordCredential(record.Snapshot)
				wantKeyID, wantScopeType := uint64(0), ""
				if keyedPersonal {
					wantKeyID, wantScopeType = keyScope.KeyID, string(keyScope.ScopeType)
				}
				if recordKeyID != wantKeyID || recordScopeType != wantScopeType {
					return nil, false, journal.ErrReplayMismatch
				}
				var life journal.Record
				if err := tx.Table("knowledge_asset_lifecycles").Select("state,version").
					Where("tenant_id=? AND knowledge_id=?", record.TenantID, record.KnowledgeID).
					Scan(&life).Error; err != nil {
					return nil, false, err
				}
				replayed = append(replayed, AssetOperationResult{
					record.KnowledgeID, record.ID,
					life.State, life.Version,
				})
			}
			return replayed, true, nil
		}
		if len(previous) > 0 {
			replayed, _, err := replay(previous)
			if err != nil {
				return err
			}
			results = replayed
			return nil
		}
		managed, err := repository.ManagedFeishuTrashSelection(tx, ids)
		if err != nil {
			return err
		}
		if managed {
			if err := s.checkManagedFeishuTrashProfile(ctx, rows); err != nil {
				return err
			}
			if err := repository.CheckManagedFeishuTrashLocalStorage(tx, ids); err != nil {
				return err
			}
			if err := repository.LockManagedFeishuTrashSources(tx, rows[0].TenantID, rows[0].KnowledgeBaseID, ids); err != nil {
				return err
			}
		}
		if err := lockAssetOperation(ctx, tx, refs); err != nil {
			return err
		}
		if keyedPersonal {
			if err := lockAssetCredential(ctx, tx, keyScope, refs); err != nil {
				return err
			}
		}
		// Two concurrent requests with one operation_id can both observe an
		// empty pre-lock lookup; the second acquires the KB and credential row
		// locks above only after the first commits. Re-read the operation under
		// those locks and replay it before authorizing a fresh trash on the
		// now-trashed document.
		if err := tx.Where("operation_id=? AND actor_id=?", operation,
			types.CallerFromContext(ctx).UserID).Order("knowledge_id").Find(&previous).Error; err != nil {
			return err
		}
		if len(previous) > 0 {
			replayed, _, replayErr := replay(previous)
			if replayErr != nil {
				return replayErr
			}
			results = replayed
			return nil
		}
		if managed {
			if err := repository.LockManagedFeishuTrashLocalStorage(tx, ids); err != nil {
				return err
			}
		}
		grant, err := access.NewResourceAuthorizer(s.transactionLoader(tx)).
			AuthorizeBatch(ctx, types.ResourceTrash, refs)
		if err != nil {
			return err
		}
		command := recycle.TrashCommand{
			TenantID: rows[0].TenantID, KBID: rows[0].KnowledgeBaseID,
			ActorID: types.CallerFromContext(ctx).UserID, OperationID: operation, Reason: request.Reason,
		}
		if keyedPersonal {
			command.CredentialKeyID = keyScope.KeyID
			command.CredentialScopeType = string(keyScope.ScopeType)
		}
		for i, row := range rows {
			if row.TenantID != command.TenantID || row.KnowledgeBaseID != command.KBID {
				return ErrInvalidAssetRequest
			}
			var version int64
			if err := tx.Raw(`SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles
WHERE tenant_id=? AND knowledge_id=?),0)`, row.TenantID, row.ID).Scan(&version).Error; err != nil {
				return err
			}
			if expected, supplied := request.ExpectedVersions[row.ID]; supplied && version != expected {
				return journal.ErrConflict
			}
			resources, err := s.protectAssetManifest(ctx, tx, grant, types.ResourceTrash, refs[i], row, nil)
			if err != nil {
				return err
			}
			recovery, err := captureAssetRecovery(tx, row)
			if err != nil {
				return err
			}
			audit, err := json.Marshal(grant.AuditSnapshot()[i])
			if err != nil {
				return err
			}
			metadata, err := json.Marshal(recovery)
			if err != nil {
				return err
			}
			command.Items = append(command.Items, recycle.Selection{
				ID: row.ID, Version: version,
				UpdatedAt: row.UpdatedAt, Resources: resources, PermissionSnapshot: audit, RecoveryMetadata: metadata,
			})
		}
		if err := grant.Require(ctx, types.ResourceTrash, refs); err != nil {
			return err
		}
		var records []recycle.TrashRecord
		if managed {
			records, err = recycle.New(tx).TrashManagedFeishuLocal(ctx, command)
		} else {
			records, err = recycle.New(tx).Trash(ctx, command)
		}
		if err != nil {
			return err
		}
		for i, record := range records {
			if err := repository.QueueAssetWikiRepairs(
				ctx,
				tx,
				record.TenantID,
				record.KnowledgeBaseID,
				record.KnowledgeID,
			); err != nil {
				return err
			}
			results = append(results, AssetOperationResult{
				record.KnowledgeID, record.ID,
				assetlifecycle.Trashed, command.Items[i].Version + 1,
			})
			payload, _ := json.Marshal(results[len(results)-1])
			if err := writeAssetLifecycleAudit(ctx, tx, record.TenantID, record.KnowledgeBaseID,
				results[len(results)-1], types.AuditActionKnowledgeTrashed); err != nil {
				return err
			}
			if err := tx.Create(&types.TaskPendingOp{
				TenantID: record.TenantID,
				TaskType: assetCancellationTask, Scope: "knowledge_asset", ScopeID: record.KnowledgeID,
				Op: "verify_task_fence", DedupKey: record.ID, Payload: payload, EnqueuedAt: time.Now().UTC(),
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	recordIDs := make([]string, 0, len(results))
	for _, result := range results {
		recordIDs = append(recordIDs, result.RecordID)
	}
	if err := drainAssetTaskCancellations(ctx, s.db, s.inspector, recordIDs); err != nil {
		logger.Warnf(ctx, "Asset cancellation retained for background retry: %v", err)
	}
	dispatchAssetWikiRepairs(ctx, s.db, s.task)
	return results, nil
}

// This first managed admission supports only the proven native, unkeyed,
// same-caller local graph. The existing authorizer remains authoritative;
// unsupported managed profiles are refused, never stripped or downgraded.
func (s *AssetLifecycleService) checkManagedFeishuTrashProfile(ctx context.Context, rows []types.Knowledge) error {
	if s == nil || s.access == nil || s.db == nil || s.access.db != s.db ||
		s.access.document == nil || s.access.document.enabled || s.access.document.reader != nil ||
		s.access.shares != nil || s.access.agents != nil || s.access.portal != nil || ctx == nil || len(rows) == 0 {
		return repository.ErrManagedFeishuTrashUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	principal, pok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	caller, cok := ctx.Value(types.CallerContextKey).(types.Caller)
	tenant, tok := ctx.Value(types.TenantIDContextKey).(uint64)
	if !pok || !cok || !tok || principal.Type != types.PrincipalWebUser || principal.ID == "" || types.IsSyntheticUserID(principal.ID) ||
		caller.UserID != principal.ID || caller.TenantID == 0 || tenant != caller.TenantID || !caller.Role.IsValid() ||
		ctx.Value(types.TenantAPIKeyScopeContextKey) != nil || ctx.Value(assetSourceMaintenanceKey{}) != nil || ctx.Value(knowledgeCleanupKey{}) != nil ||
		ctx.Value(types.WebWorkspaceAccessContextKey) != nil || ctx.Value(types.WebKnowledgeAccessContextKey) != nil {
		return repository.ErrManagedFeishuTrashUnsupported
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.ID == "" || seen[row.ID] || row.TenantID != caller.TenantID || row.KnowledgeBaseID == "" || row.KnowledgeBaseID != rows[0].KnowledgeBaseID {
			return repository.ErrManagedFeishuTrashUnsupported
		}
		seen[row.ID] = true
	}
	return repository.CheckManagedFeishuTrashRoots(s.db, s.access.keys, s.tenants)
}

func lockAssetOperation(ctx context.Context, tx *gorm.DB, refs []access.ResourceRef) error {
	// Lock live actor/membership before the KB and resource rows. Membership
	// revocation cannot race final publication through an old Context role.
	var user struct{ ID string }
	if err := tx.Table("users").Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id").Where("id=? AND is_active=true AND deleted_at IS NULL",
		types.CallerFromContext(ctx).UserID).Take(&user).Error; err != nil {
		return err
	}
	var memberships []types.TenantMember
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("user_id=? AND tenant_id=?",
		user.ID, types.CallerFromContext(ctx).TenantID).Find(&memberships).Error; err != nil {
		return err
	}
	kbIDs := []string{}
	for _, ref := range refs {
		kbIDs = append(kbIDs, ref.KBID)
	}
	sort.Strings(kbIDs)
	var kbs []struct{ ID string }
	return tx.Table("knowledge_bases").Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id IN ? AND deleted_at IS NULL", kbIDs).Order("id").Find(&kbs).Error
}

// lockAssetCredential serializes a keyed personal deletion with concurrent key
// revocation/rotation and organization-share removal. The credential and share
// rows are locked before final re-authorization so a concurrently committed
// revocation cannot slip between the check and this transaction's commit.
func lockAssetCredential(ctx context.Context, tx *gorm.DB,
	scope types.TenantAPIKeyScope, refs []access.ResourceRef,
) error {
	if scope.KeyID == 0 || scope.ScopeType != types.APIKeyScopeUserMCP {
		return access.ErrForbidden
	}
	var key struct {
		ID        uint64
		RevokedAt *time.Time
		ExpiresAt *time.Time
	}
	if err := tx.Table("tenant_api_keys").
		Select("id,revoked_at,expires_at").
		Clauses(clause.Locking{Strength: "SHARE"}).
		Where("id=? AND scope_type=? AND owner_user_id=? AND full_access=false",
			scope.KeyID, types.APIKeyScopeUserMCP, types.CallerFromContext(ctx).UserID).
		Take(&key).Error; err != nil {
		return access.ErrUnauthorized
	}
	if key.RevokedAt != nil || (key.ExpiresAt != nil && !time.Now().Before(*key.ExpiresAt)) {
		return access.ErrUnauthorized
	}
	kbIDs := make([]string, 0, len(refs))
	for _, ref := range refs {
		kbIDs = append(kbIDs, ref.KBID)
	}
	sort.Strings(kbIDs)
	var shares []struct{ ID string }
	if err := tx.Table("kb_shares").Select("id").
		Clauses(clause.Locking{Strength: "SHARE"}).
		Where("knowledge_base_id IN ?", kbIDs).Order("id").Find(&shares).Error; err != nil {
		return err
	}
	return nil
}

func (s *AssetLifecycleService) protectAssetManifest(ctx context.Context, tx *gorm.DB, grant *access.ResourceGrant,
	op types.ResourceOperation, ref access.ResourceRef, row types.Knowledge, expected []recycle.ResourceReceipt,
) ([]recycle.ResourceReceipt, error) {
	catalog := NewResourceCatalog(repository.NewResourceRepository(tx))
	storage := NewStorageBackendService(repository.NewStorageBackendRepository(tx), tx, catalog)
	// Use this transaction's connection: the outer lifecycle transaction may
	// hold the only available connection, notably in embedded deployments.
	tenant, err := repository.NewTenantRepository(tx).GetTenantByID(ctx, ref.TenantID)
	if err != nil {
		return nil, err
	}
	ctx = types.WithExecutionTenant(ctx, ref.TenantID)
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, tenant)
	if op != types.ResourceRestore && row.FilePath != "" {
		reference := row.FilePath
		if _, registered := types.ParseResourcePath(reference); !registered {
			reference, err = catalog.Register(ctx, ref.TenantID, row.FilePath,
				interfaces.ResourceRegistration{Kind: "file", OriginalName: row.FileName, Size: row.FileSize})
			if err != nil {
				return nil, err
			}
		}
		if err := catalog.Bind(ctx, reference, types.ResourceOwnerKnowledge, row.ID,
			types.ResourceRelationSourceFile); err != nil {
			return nil, err
		}
	}
	var resources []types.StoredResource
	if err := tx.Raw(`SELECT DISTINCT r.* FROM resources r JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`, ref.TenantID, row.ID).
		Scan(&resources).Error; err != nil {
		return nil, err
	}
	old := map[string]recycle.ResourceReceipt{}
	for _, receipt := range expected {
		old[receipt.ID] = receipt
	}
	if op == types.ResourceRestore && len(resources) != len(old) {
		return nil, recycle.ErrIncomplete
	}
	var receipts []recycle.ResourceReceipt
	for _, resource := range resources {
		if resource.StorageBackendID == "" && op != types.ResourceRestore {
			provider := resource.Provider
			backend, err := storage.ResolveBackend(ctx, tenant, "", provider)
			if err != nil || backend == nil {
				return nil, recycle.ErrIncomplete
			}
			// Keep historical physical URLs bound to this exact catalog row.
			if err := tx.Model(&types.StoredResource{}).
				Where("id=? AND COALESCE(storage_backend_id,'')=''", resource.ID).
				Update("storage_backend_id", backend.ID).Error; err != nil {
				return nil, err
			}
			resource.StorageBackendID = backend.ID
		}
		if resource.StorageBackendID == "" {
			return nil, recycle.ErrIncomplete
		}
		resolved, _, err := storage.ResolveFileService(ctx, tenant, resource.StorageBackendID,
			resource.Provider, strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR")))
		if err != nil {
			return nil, err
		}
		verifier, ok := resolved.(interface {
			VerifyAssetResource(context.Context, *access.ResourceGrant, types.ResourceOperation,
				access.ResourceRef, string, *recycle.ResourceReceipt) (recycle.ResourceReceipt, error)
		})
		if !ok {
			return nil, recycle.ErrIncomplete
		}
		var previous *recycle.ResourceReceipt
		if op == types.ResourceRestore {
			value, exists := old[resource.ID]
			if !exists {
				return nil, recycle.ErrIncomplete
			}
			previous = &value
		}
		receipt, err := verifier.VerifyAssetResource(ctx, grant, op, ref,
			types.BuildResourcePath(resource.Handle), previous)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, nil
}

func captureAssetRecovery(tx *gorm.DB, row types.Knowledge) (assetRecoveryMetadata, error) {
	var chunks []types.Chunk
	if err := tx.Raw(`SELECT * FROM chunks WHERE tenant_id=? AND knowledge_id=? AND deleted_at IS NULL
ORDER BY id`, row.TenantID, row.ID).Scan(&chunks).Error; err != nil {
		return assetRecoveryMetadata{}, err
	}
	var tags []types.KnowledgeTag
	if err := tx.Raw(`SELECT t.* FROM knowledge_tags t JOIN knowledge_tag_relations r ON r.tag_id=t.id
WHERE r.knowledge_id=? AND t.tenant_id=? AND t.knowledge_base_id=? ORDER BY t.id`,
		row.ID, row.TenantID, row.KnowledgeBaseID).Scan(&tags).Error; err != nil {
		return assetRecoveryMetadata{}, err
	}
	var model types.Model
	if row.EmbeddingModelID != "" {
		if err := tx.Unscoped().Table("models").Select("id,name,type,source,parameters,status,deleted_at,updated_at").
			Clauses(clause.Locking{Strength: "SHARE"}).Where("id=?",
			row.EmbeddingModelID).Take(&model).Error; err != nil {
			return assetRecoveryMetadata{}, err
		}
	}
	// Builtin YAML reconciliation updates updated_at at every Worker start.
	// Bind recovery to embedding semantics, not that operational timestamp or
	// credential/concurrency changes. Keep v1 comparison for existing records.
	legacy := struct {
		ID, Name  string
		UpdatedAt time.Time
	}{model.ID, model.Name, model.UpdatedAt}
	parameters := model.Parameters
	parameters.APIKey, parameters.AppSecret, parameters.MaxConcurrency = "", "", 0
	modelDigest := assetFactDigest([]any{
		model.ID, model.Name, model.Type, model.Source,
		parameters, model.Status, model.DeletedAt.Valid,
	})
	var kb struct{ EmbeddingModelID, IndexingStrategy string }
	if err := tx.Table("knowledge_bases").Select("embedding_model_id,indexing_strategy").
		Where("id=? AND tenant_id=?", row.KnowledgeBaseID, row.TenantID).Take(&kb).Error; err != nil {
		return assetRecoveryMetadata{}, err
	}
	return assetRecoveryMetadata{
		ModelID: row.EmbeddingModelID, ModelDigest: modelDigest,
		ModelDigestVersion: 2, LegacyModelDigest: assetFactDigest(legacy),
		ModelUsable: row.EmbeddingModelID == "" || model.Status == types.ModelStatusActive && !model.DeletedAt.Valid,
		ChunkDigest: assetFactDigest(chunks), ChunkCount: len(chunks), ParseStatus: row.ParseStatus,
		PendingSubtasks: row.PendingSubtasksCount,
		FolderPath:      row.FolderPath, Tags: tags, IndexingHash: assetFactDigest(kb),
	}, nil
}

// Restore verifies current authority and retained bytes before publishing original assets.
func (s *AssetLifecycleService) Restore(
	ctx context.Context, request AssetRestoreRequest,
) ([]AssetOperationResult, error) {
	ids, err := writeResourceIDs(request.RecordIDs)
	if err != nil || len(ids) == 0 || len(ids) > access.MaxResourceAuthorizationBatch {
		return nil, ErrInvalidAssetRequest
	}
	operation, err := assetOperationID(request.OperationID)
	if err != nil {
		return nil, err
	}
	ctx = types.WithLegacyReadScope(ctx)
	var results []AssetOperationResult
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var records []recycle.TrashRecord
		if err := tx.Where("id IN ?", ids).Order("knowledge_base_id,knowledge_id").Find(&records).Error; err != nil {
			return err
		}
		if len(records) != len(ids) {
			return access.ErrForbidden
		}
		knowledgeIDs := make([]string, 0, len(records))
		for _, record := range records {
			knowledgeIDs = append(knowledgeIDs, record.KnowledgeID)
		}
		rows, err := assetDocumentRows(tx, knowledgeIDs)
		if err != nil {
			return err
		}
		refs := assetResourceRefs(rows)
		if err := lockAssetOperation(ctx, tx, refs); err != nil {
			return err
		}
		authorizer := access.NewResourceAuthorizer(s.transactionLoader(tx))
		byID := map[string]types.Knowledge{}
		for _, row := range rows {
			byID[row.ID] = row
		}
		for _, record := range records {
			row := byID[record.KnowledgeID]
			ref := access.ResourceRef{TenantID: row.TenantID, KBID: row.KnowledgeBaseID, KnowledgeID: row.ID}
			var life journal.Record
			if err := tx.Where("tenant_id=? AND knowledge_id=?", row.TenantID, row.ID).Take(&life).Error; err != nil {
				return err
			}
			if record.RestoredAt != nil {
				_, err := authorizer.AuthorizeBatch(ctx, types.ResourceInspectAsset, []access.ResourceRef{ref})
				if err != nil {
					return err
				}
				results = append(results, AssetOperationResult{row.ID, record.ID, life.State, life.Version})
				continue
			}
			if expected, supplied := request.ExpectedVersions[record.ID]; supplied && expected != life.Version {
				return journal.ErrConflict
			}
			grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceRestore, []access.ResourceRef{ref})
			if err != nil {
				return err
			}
			var manifest []recycle.ResourceReceipt
			if err := json.Unmarshal([]byte(record.Manifest), &manifest); err != nil {
				return err
			}
			if _, err := s.protectAssetManifest(ctx, tx, grant, types.ResourceRestore, ref, row, manifest); err != nil {
				return err
			}
			var original struct {
				RecoveryMetadata assetRecoveryMetadata `json:"recovery_metadata"`
			}
			if err := json.Unmarshal([]byte(record.Snapshot), &original); err != nil {
				return err
			}
			current, err := captureAssetRecovery(tx, row)
			if err != nil {
				return err
			}
			old := original.RecoveryMetadata
			modelMatches := old.ModelDigest == current.ModelDigest
			if old.ModelDigestVersion == 0 {
				modelMatches = old.ModelDigest == current.LegacyModelDigest
			}
			if !current.ModelUsable || old.ModelID != current.ModelID || !modelMatches ||
				old.IndexingHash != current.IndexingHash || old.ChunkDigest != current.ChunkDigest ||
				old.ParseStatus != types.ParseStatusCompleted || current.ParseStatus != types.ParseStatusCompleted ||
				old.PendingSubtasks != 0 || current.PendingSubtasks != 0 {
				return recycle.ErrRebuildRequired
			}
			if err := restoreAssetTags(tx, row, old.Tags); err != nil {
				return err
			}
			caller := types.CallerFromContext(ctx)
			var member types.TenantMember
			_ = tx.Where("user_id=? AND tenant_id=? AND status='active' AND deleted_at IS NULL",
				caller.UserID, row.TenantID).Take(&member).Error
			var identity assetAccessIdentity
			if err := tx.Table("users").Select("is_system_admin").
				Where("id=? AND is_active=true AND deleted_at IS NULL",
					caller.UserID).Take(&identity).Error; err != nil {
				return err
			}
			command := recycle.RestoreCommand{
				TenantID: row.TenantID, KBID: row.KnowledgeBaseID,
				ActorID: caller.UserID, RecordID: record.ID, OperationID: operation, ExpectedVersion: life.Version,
				SpaceAdministrator:             member.Role.HasPermission(types.TenantRoleAdmin),
				EnterpriseRestoreAdministrator: identity.IsSystemAdmin,
			}
			if err := grant.Require(ctx, types.ResourceRestore, []access.ResourceRef{ref}); err != nil {
				return err
			}
			store := recycle.New(tx)
			if life.State == assetlifecycle.Trashed {
				if _, err := store.BeginRestore(ctx, command); err != nil {
					return err
				}
				command.ExpectedVersion++
			}
			// Recheck through a new restoring grant: its version necessarily
			// differs from the pre-transition trash grant.
			if _, err := authorizer.AuthorizeBatch(ctx, types.ResourceRestore, []access.ResourceRef{ref}); err != nil {
				return err
			}
			digest := sha256.Sum256([]byte(record.Manifest))
			command.ManifestDigest, command.IndexesVerified = hex.EncodeToString(digest[:]), true
			if _, err := store.FinishRestore(ctx, command); err != nil {
				return err
			}
			err = repository.ReconcileRestoredAssetWiki(ctx, tx, row.TenantID, row.KnowledgeBaseID, row.ID)
			if err != nil {
				return err
			}
			results = append(results, AssetOperationResult{
				row.ID, record.ID,
				assetlifecycle.Active, command.ExpectedVersion + 1,
			})
			if err := writeAssetLifecycleAudit(ctx, tx, row.TenantID, row.KnowledgeBaseID,
				results[len(results)-1], types.AuditActionKnowledgeRestored); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		dispatchAssetWikiRepairs(ctx, s.db, s.task)
	}
	return results, err
}

// Reuse the existing audit service/repository inside the lifecycle transaction.
// The governance log contains IDs and versions, never sensitive titles, body,
// source locators, permission snapshots or free-text deletion reasons.
func writeAssetLifecycleAudit(ctx context.Context, tx *gorm.DB, tenant uint64, kb string,
	result AssetOperationResult, action types.AuditAction,
) error {
	caller := types.CallerFromContext(ctx)
	var member struct{ Role types.TenantRole }
	if err := tx.Table("tenant_members").Select("role").Where(
		"user_id=? AND tenant_id=? AND status='active' AND deleted_at IS NULL",
		caller.UserID, caller.TenantID).Scan(&member).Error; err != nil {
		return err
	}
	detailsRecord := map[string]any{
		"knowledge_id": result.KnowledgeID,
		"record_id":    result.RecordID,
		"state":        result.State,
		"version":      result.Version,
	}
	if scope, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed && scope.KeyID != 0 {
		// Audit binds the real Key owner (ActorUserID) to the calling key id.
		// Details never contain tokens, names, titles or document text.
		detailsRecord["credential_key_id"] = scope.KeyID
		detailsRecord["credential_scope_type"] = string(scope.ScopeType)
	}
	details, err := json.Marshal(detailsRecord)
	if err != nil {
		return err
	}
	return NewAuditLogService(repository.NewAuditLogRepository(tx)).Log(ctx, &types.AuditLog{
		TenantID: tenant, ActorUserID: caller.UserID, ActorRole: string(member.Role), Action: action,
		ScopeType: "knowledge_base", ScopeID: kb, TargetType: "knowledge", TargetID: result.KnowledgeID,
		Outcome: types.AuditOutcomeSuccess, Details: types.JSON(details),
	})
}

func restoreAssetTags(tx *gorm.DB, row types.Knowledge, tags []types.KnowledgeTag) error {
	for _, tag := range tags {
		var current types.KnowledgeTag
		err := tx.Where("id=?", tag.ID).Take(&current).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			var collision int64
			if err := tx.Model(&types.KnowledgeTag{}).Where("tenant_id=? AND knowledge_base_id=? AND name=?",
				row.TenantID, row.KnowledgeBaseID, tag.Name).Count(&collision).Error; err != nil || collision != 0 {
				return journal.ErrConflict
			}
			if err := tx.Create(&tag).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if current.TenantID != row.TenantID || current.KnowledgeBaseID != row.KnowledgeBaseID {
			return journal.ErrConflict
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&types.KnowledgeTagRelation{
			KnowledgeID: row.ID, TagID: tag.ID,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}
