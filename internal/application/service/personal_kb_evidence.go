package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type personalDocumentEvidence struct {
	Resources           []recycle.ResourceReceipt
	ResourceFingerprint string
	Recovery            []byte
	PermissionSnap      []byte
}

func personalResourceRowsFingerprint(resources []types.StoredResource) (string, error) {
	type resourceFact struct {
		ID, Handle, TenantID, BackendID, Provider, PhysicalPath, LocationHash, ContentHash, State, Lifecycle string
		Size                                                                                                 int64
		Deleted, Expired                                                                                     bool
	}
	facts := make([]resourceFact, 0, len(resources))
	for _, resource := range resources {
		facts = append(facts, resourceFact{
			ID: resource.ID, Handle: resource.Handle, TenantID: fmt.Sprint(resource.TenantID),
			BackendID: resource.StorageBackendID, Provider: resource.Provider,
			PhysicalPath: resource.PhysicalPath, LocationHash: resource.LocationHash,
			ContentHash: resource.ContentHash, State: resource.State, Lifecycle: resource.Lifecycle,
			Size: resource.Size, Deleted: resource.DeletedAt.Valid, Expired: resource.ExpiresAt != nil,
		})
	}
	sort.Slice(facts, func(i, j int) bool { return facts[i].ID < facts[j].ID })
	encoded, err := json.Marshal(facts)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func personalKBRefs(q *personalKBQualification) []access.ResourceRef {
	refs := make([]access.ResourceRef, 0, len(q.Documents))
	for _, doc := range q.Documents {
		refs = append(refs, access.ResourceRef{
			TenantID: q.Base.TenantID, KBID: q.Base.KnowledgeBaseID, KnowledgeID: doc.ID,
		})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].KnowledgeID < refs[j].KnowledgeID })
	return refs
}

func personalKBAuditSnapshot(grant *access.ResourceGrant, knowledgeID string) (json.RawMessage, error) {
	for _, entry := range grant.AuditSnapshot() {
		if entry.KnowledgeID == knowledgeID {
			raw, err := json.Marshal(entry)
			if err != nil {
				return nil, err
			}
			return raw, nil
		}
	}
	return nil, access.ErrForbidden
}

// collectPersonalTrashEvidence performs bounded, non-locking file verification
// before the final write transaction. It never registers resources or writes a
// binding: personal container recovery requires pre-enrolled immutable resources.
func (s *AssetLifecycleService) collectPersonalTrashEvidence(
	ctx context.Context, db *gorm.DB, q *personalKBQualification,
) (map[string]personalDocumentEvidence, error) {
	evidence := map[string]personalDocumentEvidence{}
	if len(q.Documents) == 0 {
		return evidence, nil
	}
	refs := personalKBRefs(q)
	grant, err := access.NewResourceAuthorizer(s.access).
		AuthorizeBatch(ctx, types.ResourceTrash, refs)
	if err != nil {
		return nil, err
	}
	refByID := map[string]access.ResourceRef{}
	for _, ref := range refs {
		refByID[ref.KnowledgeID] = ref
	}
	tenant, err := repository.NewTenantRepository(db).GetTenantByID(ctx, q.Base.TenantID)
	if err != nil || tenant == nil || tenant.ID != q.Base.TenantID {
		return nil, recycle.ErrIncomplete
	}
	for _, doc := range q.Documents {
		ref := refByID[doc.ID]
		var persisted types.Knowledge
		if err := db.WithContext(ctx).Raw(
			"SELECT * FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL",
			doc.ID, q.Base.TenantID, q.Base.KnowledgeBaseID).Scan(&persisted).Error; err != nil {
			return nil, err
		}
		if persisted.ID != doc.ID {
			return nil, access.ErrForbidden
		}
		var resources []types.StoredResource
		if err := db.WithContext(ctx).Raw(`SELECT DISTINCT r.* FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`,
			q.Base.TenantID, doc.ID).Scan(&resources).Error; err != nil {
			return nil, err
		}
		if persisted.FilePath != "" && len(resources) == 0 {
			return nil, recycle.ErrIncomplete
		}
		receipts := make([]recycle.ResourceReceipt, 0, len(resources))
		for _, resource := range resources {
			if resource.ID == "" || resource.TenantID != q.Base.TenantID ||
				resource.State != types.ResourceStateActive || resource.DeletedAt.Valid ||
				resource.Lifecycle != types.ResourceLifecyclePersistent || resource.ExpiresAt != nil ||
				resource.Size < 0 || resource.StorageBackendID == "" || resource.Provider == "" ||
				resource.Provider == "dummy" {
				return nil, recycle.ErrIncomplete
			}
			backend, err := repository.NewStorageBackendRepository(db).GetByID(
				ctx, q.Base.TenantID, resource.StorageBackendID)
			if err != nil || backend == nil || backend.Status != types.StorageBackendStatusActive ||
				backend.DeletedAt.Valid {
				return nil, recycle.ErrIncomplete
			}
			catalog := NewResourceCatalog(repository.NewResourceRepository(db))
			resolved, _, err := NewStorageBackendService(repository.NewStorageBackendRepository(db), db, catalog).
				ResolveFileService(ctx, tenant, resource.StorageBackendID, resource.Provider,
					strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR")))
			if err != nil {
				return nil, recycle.ErrIncomplete
			}
			verifier, ok := resolved.(interface {
				VerifyAssetResource(context.Context, *access.ResourceGrant, types.ResourceOperation,
					access.ResourceRef, string, *recycle.ResourceReceipt) (recycle.ResourceReceipt, error)
			})
			if !ok {
				return nil, recycle.ErrIncomplete
			}
			receipt, err := verifier.VerifyAssetResource(ctx, grant, types.ResourceTrash,
				ref, types.BuildResourcePath(resource.Handle), nil)
			if err != nil {
				return nil, err
			}
			receipts = append(receipts, receipt)
		}
		if persisted.FilePath != "" {
			matched := false
			for _, receipt := range receipts {
				var count int64
				if err := db.WithContext(ctx).Table("resources").
					Where("id=? AND tenant_id=? AND ('resource://' || handle=? OR physical_path=?)",
						receipt.ID, q.Base.TenantID, persisted.FilePath, persisted.FilePath).
					Count(&count).Error; err != nil {
					return nil, err
				}
				if count > 0 {
					matched = true
				}
			}
			if !matched {
				return nil, recycle.ErrIncomplete
			}
		}
		fingerprint, err := personalResourceRowsFingerprint(resources)
		if err != nil {
			return nil, err
		}
		if persisted.FilePath != "" {
			matchedHash := false
			for _, receipt := range receipts {
				if len(receipt.SHA256) == 64 {
					for _, resource := range resources {
						if resource.ID == receipt.ID && strings.EqualFold(resource.ContentHash, receipt.SHA256) {
							matchedHash = true
						}
					}
				}
			}
			if !matchedHash {
				return nil, recycle.ErrIncomplete
			}
		}
		recovery, err := captureAssetRecovery(db.WithContext(ctx), persisted)
		if err != nil {
			return nil, err
		}
		if !recovery.ModelUsable {
			return nil, personalKBErr(assetlifecycle.KBReasonEmbeddingModelUnavailable)
		}
		recoveryRaw, err := json.Marshal(recovery)
		if err != nil {
			return nil, err
		}
		auditRaw, err := personalKBAuditSnapshot(grant, doc.ID)
		if err != nil {
			return nil, err
		}
		evidence[doc.ID] = personalDocumentEvidence{
			Resources: receipts, ResourceFingerprint: fingerprint,
			Recovery: recoveryRaw, PermissionSnap: auditRaw,
		}
	}
	if err := grant.Require(ctx, types.ResourceTrash, refs); err != nil {
		return nil, err
	}
	return evidence, nil
}

func personalRecoveryMatches(old, current assetRecoveryMetadata) bool {
	modelMatches := old.ModelDigest == current.ModelDigest
	if old.ModelDigestVersion == 0 {
		modelMatches = old.ModelDigest == current.LegacyModelDigest
	}
	return current.ModelUsable && old.ModelID == current.ModelID && modelMatches &&
		old.IndexingHash == current.IndexingHash && old.ChunkDigest == current.ChunkDigest &&
		old.ParseStatus == types.ParseStatusCompleted && current.ParseStatus == types.ParseStatusCompleted &&
		old.PendingSubtasks == 0 && current.PendingSubtasks == 0
}

func personalKBReceipts(raw json.RawMessage) ([]recycle.ResourceReceipt, error) {
	var receipts []recycle.ResourceReceipt
	if len(raw) == 0 || json.Unmarshal(raw, &receipts) != nil {
		return nil, recycle.ErrIncomplete
	}
	return receipts, nil
}

func personalKBReceiptDigest(receipts []recycle.ResourceReceipt) (string, error) {
	normalized := append([]recycle.ResourceReceipt{}, receipts...)
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].ID < normalized[j].ID })
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// verifyPersonalRestoreLocked rechecks current resource row bindings and
// immutable manifest evidence under the write lock. File hashes were collected
// in the bounded preflight outside this lock.
func verifyPersonalRestoreLocked(
	tx *gorm.DB, tenant uint64, _ string, knowledge string,
	expected []recycle.ResourceReceipt, expectedFingerprint string,
) error {
	var resources []types.StoredResource
	if tx.Name() == "postgres" {
		// Lock the exact binding and resource rows without combining FOR SHARE
		// with DISTINCT (PostgreSQL rejects that clause combination).
		var bindings []string
		if err := tx.Raw(`SELECT id FROM resource_bindings
WHERE tenant_id=? AND owner_type='knowledge' AND owner_id=? ORDER BY id FOR SHARE`,
			tenant, knowledge).Scan(&bindings).Error; err != nil {
			return err
		}
		var resourceIDs []string
		if err := tx.Raw(`SELECT DISTINCT r.id FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`,
			tenant, knowledge).Scan(&resourceIDs).Error; err != nil {
			return err
		}
		if len(resourceIDs) > 0 {
			var locked []struct{ ID string }
			if err := tx.Raw(`SELECT id FROM resources WHERE tenant_id=? AND id IN ? ORDER BY id FOR SHARE`,
				tenant, resourceIDs).Scan(&locked).Error; err != nil {
				return err
			}
		}
	}
	if err := tx.Raw(`SELECT DISTINCT r.* FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`,
		tenant, knowledge).Scan(&resources).Error; err != nil {
		return err
	}
	if len(resources) != len(expected) {
		return recycle.ErrIncomplete
	}
	fingerprint, err := personalResourceRowsFingerprint(resources)
	if err != nil || expectedFingerprint == "" || fingerprint != expectedFingerprint {
		return recycle.ErrIncomplete
	}
	byID := map[string]types.StoredResource{}
	for _, resource := range resources {
		byID[resource.ID] = resource
	}
	for _, receipt := range expected {
		resource, ok := byID[receipt.ID]
		if !ok || resource.TenantID != tenant || resource.State != types.ResourceStateActive ||
			resource.DeletedAt.Valid || resource.Lifecycle != types.ResourceLifecyclePersistent ||
			resource.ExpiresAt != nil || resource.Size < 0 ||
			(resource.Size > 0 && resource.Size != receipt.Size) ||
			(resource.ContentHash != "" && !strings.EqualFold(resource.ContentHash, receipt.SHA256)) {
			return recycle.ErrIncomplete
		}
		if _, ok := types.ParseResourcePath(types.BuildResourcePath(resource.Handle)); !ok {
			return recycle.ErrIncomplete
		}
	}
	return nil
}

func personalContainerRestoreProofContext(
	ctx context.Context, tenant uint64, kb, owner, recordID string,
) context.Context {
	return context.WithValue(ctx, personalKBContainerRestoreKey{}, &personalKBContainerRestoreProof{
		TenantID: tenant, KBID: kb, OwnerID: owner, RecordID: recordID,
	})
}

func personalKBPolicyWindow(
	tx *gorm.DB, tenant uint64, kb string, trashedAt time.Time,
) (assetlifecycle.RestoreWindow, error) {
	policy := assetlifecycle.DefaultPolicy()
	var configured struct{ Settings string }
	if err := tx.Table("knowledge_asset_policies").Select("settings").
		Where("tenant_id=? AND knowledge_base_id=?", tenant, kb).Take(&configured).Error; err == nil {
		if json.Unmarshal([]byte(configured.Settings), &policy) != nil || policy.Validate() != nil {
			return "", assetlifecycle.ErrPersonalKBRestoreWindow
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	window, err := policy.RestoreWindowAt(trashedAt, time.Now().UTC())
	if err != nil {
		return "", assetlifecycle.ErrPersonalKBRestoreWindow
	}
	return window, nil
}

func personalKBRestoreAuthority(
	ctx context.Context, tx *gorm.DB, containerTenant uint64, containerKB string,
	containerActor, actorID string, window assetlifecycle.RestoreWindow,
) error {
	switch window {
	case assetlifecycle.EmployeeWindow:
		// Employee-window restoration of a personal container belongs only to
		// the original qualified owner. A system administrator does not inherit
		// an owner's employee-window authority, including cross-tenant access.
		if actorID != containerActor {
			return assetlifecycle.ErrPersonalKBRestoreWindow
		}
		principal, ok := types.PrincipalFromContext(ctx)
		caller := types.CallerFromContext(ctx)
		if !ok || principal.Type != types.PrincipalWebUser || principal.ID != actorID ||
			caller.UserID != actorID || caller.TenantID != containerTenant || types.IsSyntheticUserID(actorID) {
			return access.ErrForbidden
		}
		if _, err := qualifyPersonalKBOwnerForTest(ctx, tx, actorID, containerKB, true, true); err != nil {
			return err
		}
		return nil
	case assetlifecycle.AdminWindow:
		// Lock the acting system administrator's live authority row for the
		// whole transaction; a concurrent revocation must serialize with, and
		// win over, publication. The original owner is locked below in the same
		// owner-before-admin order used by every restore phase.
		adminID, ok, err := livePersonalKBRestoreAdmin(ctx, tx, true)
		if err != nil {
			return err
		}
		if !ok || adminID != actorID {
			return assetlifecycle.ErrPersonalKBRestoreWindow
		}
		if _, err := qualifyPersonalKBOwnerForTest(ctx, tx, containerActor, containerKB, true, true); err != nil {
			return err
		}
		return nil
	default:
		return assetlifecycle.ErrPersonalKBRestoreWindow
	}
}

func qualifyPersonalKBOwnerForTest(
	ctx context.Context, tx *gorm.DB, ownerID, kbID string, lock, allowDeleted bool,
) (*personalKBQualification, error) {
	return (&AssetLifecycleService{}).qualifyPersonalKBOwner(ctx, tx, ownerID, kbID, lock, allowDeleted)
}
