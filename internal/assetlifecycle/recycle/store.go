// Package recycle persists recoverable trash without destroying knowledge,
// chunks or files. Its caller must authorize the current actor and verify each
// resource receipt against storage before invoking Trash.
package recycle

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrIncomplete prevents trash when the original cannot be retained.
var ErrIncomplete = errors.New("asset retention manifest is incomplete")

// ErrPersonalContainerGrantInvalid rejects personal-container trash without
// the exact server-persisted grant and container record binding this command.
var ErrPersonalContainerGrantInvalid = errors.New("personal knowledge base recovery grant is invalid")

// TrashRecordID returns the deterministic document trash record ID for an
// operation and knowledge pair.
func TrashRecordID(operationIDValue, knowledgeID string) string {
	return operationID(operationIDValue, knowledgeID)
}

// ResourceReceipt identifies immutable bytes verified by the lifecycle service.
type ResourceReceipt struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Selection binds admission to a current knowledge/content/lifecycle snapshot.
type Selection struct {
	ID        string
	Version   int64
	UpdatedAt time.Time
	Resources []ResourceReceipt
	// PermissionSnapshot is server-produced audit evidence, never authority.
	PermissionSnapshot json.RawMessage `json:"permission_snapshot,omitempty"`
	RecoveryMetadata   json.RawMessage `json:"recovery_metadata,omitempty"`
}

// TrashCommand is internal service input, never decoded from an HTTP body.
type TrashCommand struct {
	TenantID    uint64
	KBID        string
	ActorID     string
	OperationID string
	Reason      string
	// CredentialKeyID / CredentialScopeType bind a keyed operation to the
	// authenticated credential that authorized it. They are server-set audit
	// and replay evidence, never client input. Omitted when unkeyed so legacy
	// request fingerprints stay byte-identical.
	CredentialKeyID     uint64 `json:"credential_key_id,omitempty"`
	CredentialScopeType string `json:"credential_scope_type,omitempty"`
	// Cause is server-produced. HTTP lifecycle DTOs never contain this field.
	// Non-user causes require the caller's persisted source-operation proof.
	Cause assetlifecycle.Cause
	Items []Selection
}

// TrashRecord supplies governance metadata; private recovery material is omitted.
type TrashRecord struct {
	ID              string     `json:"id" gorm:"primaryKey"`
	TenantID        uint64     `json:"tenant_id"`
	KnowledgeID     string     `json:"knowledge_id"`
	KnowledgeBaseID string     `json:"knowledge_base_id"`
	ActorID         string     `json:"actor_id"`
	OperationID     string     `json:"operation_id"`
	Reason          string     `json:"reason"`
	TrashedAt       time.Time  `json:"trashed_at"`
	RestoredAt      *time.Time `json:"restored_at,omitempty"`
	Snapshot        string     `json:"-"`
	Manifest        string     `json:"-"`
	RequestHash     string     `json:"-"`
}

// TableName pins the recovery table name.
func (TrashRecord) TableName() string { return "knowledge_trash_records" }

// Store participates in the caller's database; it never changes byte storage.
type Store struct{ db *gorm.DB }

// New constructs a transactional recycle adapter.
func New(db *gorm.DB) *Store { return &Store{db: db} }

type knowledge struct {
	ID                 string
	TenantID           uint64
	KnowledgeBaseID    string
	FilePath           string
	EnableStatus       string
	ParseStatus        string
	Metadata           string `json:"-"`
	UpdatedAt          time.Time
	PermissionSnapshot json.RawMessage `gorm:"-" json:"permission_snapshot,omitempty"`
	RecoveryMetadata   json.RawMessage `gorm:"-" json:"recovery_metadata,omitempty"`
}

func operationID(request, knowledgeID string) string {
	sum := sha256.Sum256([]byte(request + "\x00" + knowledgeID))
	return hex.EncodeToString(sum[:])
}

type personalContainerDigestItem struct {
	KnowledgeID        string            `json:"knowledge_id"`
	Version            int64             `json:"version"`
	UpdatedAt          time.Time         `json:"updated_at"`
	Resources          []ResourceReceipt `json:"resources"`
	PermissionSnapshot json.RawMessage   `json:"permission_snapshot,omitempty"`
	RecoveryMetadata   json.RawMessage   `json:"recovery_metadata,omitempty"`
}

type personalContainerDigestValue struct {
	TenantID uint64                        `json:"tenant_id"`
	KBID     string                        `json:"knowledge_base_id"`
	ActorID  string                        `json:"actor_id"`
	Items    []personalContainerDigestItem `json:"items"`
}

// PersonalContainerManifestDigest returns the exact canonical digest binding
// the personal container record to the ordered document selections.
func PersonalContainerManifestDigest(tenantID uint64, kbID, actorID string, items []Selection) (string, error) {
	normalized := append([]Selection(nil), items...)
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].ID < normalized[j].ID })
	value := personalContainerDigestValue{TenantID: tenantID, KBID: kbID, ActorID: actorID}
	for _, item := range normalized {
		resources := append([]ResourceReceipt{}, item.Resources...)
		sort.Slice(resources, func(i, j int) bool { return resources[i].ID < resources[j].ID })
		value.Items = append(value.Items, personalContainerDigestItem{
			KnowledgeID: item.ID, Version: item.Version, UpdatedAt: item.UpdatedAt.UTC(),
			Resources:          resources,
			PermissionSnapshot: append(json.RawMessage(nil), item.PermissionSnapshot...),
			RecoveryMetadata:   append(json.RawMessage(nil), item.RecoveryMetadata...),
		})
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// Trash serializes risk admission on the KB, installs retention/suppression
// first, then commits soft visibility and lifecycle/audit events atomically.
// It does not call any destructive deletion service or adjust physical quota.
func (s *Store) Trash(ctx context.Context, c TrashCommand) ([]TrashRecord, error) {
	return s.trash(ctx, c, false, false)
}

// TrashPersonalContainer is only called by the dedicated, server-qualified
// personal knowledge-base container operation. It preserves every retention,
// manifest, source-suppression, Wiki-hold and journal invariant while using
// the reviewed container exemption instead of ordinary document batch risk.
// Request DTOs can never reach this method directly.
func (s *Store) TrashPersonalContainer(ctx context.Context, c TrashCommand) ([]TrashRecord, error) {
	return s.trash(ctx, c, false, true)
}

// TrashManagedFeishuLocal is the fixed service composition's retained local
// operation, not a source/publisher grant. Its private issuer independently
// binds the actual recovery record, current publication and exact CAS.
func (s *Store) TrashManagedFeishuLocal(ctx context.Context, c TrashCommand) ([]TrashRecord, error) {
	if c.Cause != "" && c.Cause != assetlifecycle.UserTrash {
		return nil, ErrIncomplete
	}
	return s.trash(ctx, c, true, false)
}

func (s *Store) trash(
	ctx context.Context, c TrashCommand, managedLocal, personalContainer bool,
) ([]TrashRecord, error) {
	if c.Cause == "" {
		c.Cause = assetlifecycle.UserTrash
	}
	target := assetlifecycle.Trashed
	switch c.Cause {
	case assetlifecycle.UserTrash, assetlifecycle.SourceDeleted:
	case assetlifecycle.RevisionReplaced:
		target = assetlifecycle.Archived
	case assetlifecycle.SourceRevoked:
		target = assetlifecycle.Revoked
	default:
		return nil, errors.New("invalid retained asset cause")
	}
	if c.TenantID == 0 || c.KBID == "" || c.ActorID == "" || c.OperationID == "" || len(c.OperationID) > 64 ||
		len(c.Items) == 0 || len(c.Items) > 200 {
		return nil, errors.New("invalid trash command")
	}
	items := append([]Selection(nil), c.Items...)
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	for n, item := range items {
		if item.ID == "" || item.Version < 0 || item.UpdatedAt.IsZero() || (n > 0 && items[n-1].ID == item.ID) {
			return nil, errors.New("invalid trash selection")
		}
		items[n].UpdatedAt = item.UpdatedAt.UTC()
		if len(item.PermissionSnapshot) > 16384 ||
			(len(item.PermissionSnapshot) > 0 && !json.Valid(item.PermissionSnapshot)) {
			return nil, errors.New("invalid permission audit snapshot")
		}
		items[n].PermissionSnapshot = append(json.RawMessage(nil), item.PermissionSnapshot...)
		if len(item.RecoveryMetadata) > 1<<20 ||
			(len(item.RecoveryMetadata) > 0 && !json.Valid(item.RecoveryMetadata)) {
			return nil, errors.New("invalid recovery metadata")
		}
		items[n].RecoveryMetadata = append(json.RawMessage(nil), item.RecoveryMetadata...)
		items[n].Resources = append([]ResourceReceipt(nil), item.Resources...)
		sort.Slice(items[n].Resources, func(i, j int) bool {
			return items[n].Resources[i].ID < items[n].Resources[j].ID
		})
	}
	c.Items = items
	c.Reason = strings.TrimSpace(c.Reason)
	encoded, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	requestDigest := sha256.Sum256(encoded)
	requestHash := hex.EncodeToString(requestDigest[:])
	var records []TrashRecord
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// This metadata lock grants no content access. It serializes the ratio
		// snapshot and all lifecycle operations targeting the same KB.
		var kb struct {
			ID       string
			TenantID uint64
		}
		if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", c.KBID, c.TenantID).Take(&kb).Error; err != nil {
			return err
		}
		var existing []TrashRecord
		if err := tx.Where("tenant_id=? AND operation_id=?", c.TenantID, c.OperationID).
			Order("knowledge_id").Find(&existing).Error; err != nil {
			return err
		}
		if len(existing) > 0 {
			// Same-tenant operation IDs are not enough: a replay must match the
			// exact actor and payload. For a keyed invocation the request hash
			// also binds the server-authenticated credential, so another key (or
			// an unkeyed web request) with the same operation_id conflicts instead
			// of retrieving someone else's previous result.
			if len(existing) != len(items) {
				return journal.ErrReplayMismatch
			}
			for n, row := range existing {
				if row.KnowledgeID != items[n].ID || row.ActorID != c.ActorID || row.KnowledgeBaseID != c.KBID ||
					row.Reason != c.Reason || row.RequestHash != requestHash {
					return journal.ErrReplayMismatch
				}
			}
			records = existing
			return nil
		}
		if c.CredentialKeyID != 0 && c.CredentialScopeType != "user_mcp" {
			return errors.New("invalid trash credential binding")
		}
		// Serialize employee 24h admission across KBs as well as credentials.
		// The actor row is created transactionally and retained as a lock key.
		if err := tx.Exec(`INSERT INTO knowledge_asset_actor_locks(tenant_id,actor_id) VALUES(?,?)
ON CONFLICT(tenant_id,actor_id) DO NOTHING`, c.TenantID, c.ActorID).Error; err != nil {
			return err
		}
		var lock struct{ ActorID string }
		if err := tx.Table("knowledge_asset_actor_locks").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("tenant_id=? AND actor_id=?", c.TenantID, c.ActorID).Take(&lock).Error; err != nil {
			return err
		}
		p := assetlifecycle.DefaultPolicy()
		core := false
		var configured struct {
			Settings      string
			CoreProtected bool
		}
		err := tx.Table("knowledge_asset_policies").Where("tenant_id=? AND knowledge_base_id=?", c.TenantID, c.KBID).
			Take(&configured).Error
		if err == nil {
			if err = json.Unmarshal([]byte(configured.Settings), &p); err != nil {
				return err
			}
			core = configured.CoreProtected
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var active, previous int64
		if err := tx.Table("knowledges").
			Where("tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", c.TenantID, c.KBID).
			Where(`NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles a WHERE a.tenant_id=knowledges.tenant_id
AND a.knowledge_id=knowledges.id AND a.state<>'active')`).
			Count(&active).Error; err != nil {
			return err
		}
		if err := tx.Model(&journal.Event{}).
			Where("tenant_id=? AND actor_id=? AND cause=? AND to_state=? AND created_at>?",
				c.TenantID, c.ActorID, assetlifecycle.UserTrash, assetlifecycle.Trashed,
				time.Now().UTC().Add(-24*time.Hour)).
			Where("from_state=?", assetlifecycle.Active).
			Count(&previous).Error; err != nil {
			return err
		}
		if !personalContainer {
			decision, err := p.EmployeeDeleteRisk(assetlifecycle.RiskBasis{
				Selected: len(items), PreviouslyDeleted: int(previous),
				ActiveInKB: int(active), CoreProtected: core,
			})
			if err != nil {
				return err
			}
			if c.Cause == assetlifecycle.UserTrash {
				if err = decision.AdmitP0(c.Reason); err != nil {
					return err
				}
			}
		} else {
			if core || c.Cause != assetlifecycle.UserTrash {
				return ErrPersonalContainerGrantInvalid
			}
			// Re-read the exact KB updated_at only for the dedicated PG
			// container path (SQLite's older fixture tables omit this column and
			// still exercise the persisted grant's digest/count binding).
			if tx.Name() == "postgres" {
				var kbVersion struct{ UpdatedAt time.Time }
				if err := tx.Table("knowledge_bases").Select("updated_at").
					Where("id=? AND tenant_id=?", kb.ID, kb.TenantID).Take(&kbVersion).Error; err != nil {
					return err
				}
				if err := verifyPersonalContainerGrant(tx, c, kb.ID, kb.TenantID,
					kbVersion.UpdatedAt, items); err != nil {
					return err
				}
			} else if err := verifyPersonalContainerGrantSQLite(tx, c, kb.ID, kb.TenantID, items); err != nil {
				return err
			}
		}
		for _, item := range items {
			row, err := loadKnowledge(tx, c.TenantID, c.KBID, item)
			if err != nil {
				return err
			}
			if row.ParseStatus == "deleting" {
				return journal.ErrConflict
			}
			manifest, err := retainResources(tx, c.TenantID, item)
			if err != nil {
				return err
			}
			if row.FilePath != "" {
				var original int64
				for _, receipt := range item.Resources {
					var n int64
					if err := tx.Table("resources").
						Where("id=? AND tenant_id=? AND ('resource://' || handle=? OR physical_path=?)",
							receipt.ID, c.TenantID, row.FilePath, row.FilePath).Count(&n).Error; err != nil {
						return err
					}
					original += n
				}
				if original == 0 {
					return ErrIncomplete
				}
			}
			row.PermissionSnapshot = item.PermissionSnapshot
			row.RecoveryMetadata = item.RecoveryMetadata
			snapshot, err := json.Marshal(row)
			if err != nil {
				return err
			}
			record := TrashRecord{
				ID:       uuid.NewSHA1(uuid.NameSpaceOID, []byte(operationID(c.OperationID, item.ID))).String(),
				TenantID: c.TenantID, KnowledgeID: item.ID, KnowledgeBaseID: c.KBID,
				ActorID: c.ActorID, OperationID: c.OperationID,
				Reason: c.Reason, TrashedAt: time.Now().UTC(), Snapshot: string(snapshot), Manifest: manifest,
				RequestHash: requestHash,
			}
			if err := tx.Create(&record).Error; err != nil {
				return err
			}
			if err := protectBindings(tx, c.TenantID, record.ID, item.ID, item.Resources); err != nil {
				return err
			}
			if err := retainWikiContributions(tx, c.TenantID, c.KBID, item.ID, record.ID); err != nil {
				return err
			}
			if c.Cause == assetlifecycle.UserTrash {
				if err := suppress(tx, row, record.ID); err != nil {
					return err
				}
			}
			stamp, err := knowledgeTimestampCAS(tx, c.TenantID, item.ID, item.UpdatedAt)
			if err != nil {
				return err
			}
			if managedLocal {
				if err := issueManagedFeishuTrash(tx, c, item, record); err != nil {
					return err
				}
			}
			changed := tx.Table("knowledges").Where("id=? AND tenant_id=? AND deleted_at IS NULL AND updated_at=?",
				item.ID, c.TenantID, stamp).Updates(map[string]any{"deleted_at": record.TrashedAt})
			if changed.Error != nil {
				return changed.Error
			}
			if changed.RowsAffected != 1 {
				return journal.ErrConflict
			}
			digest := sha256.Sum256(append(snapshot, []byte(manifest)...))
			_, err = journal.New(tx).Commit(ctx, journal.Command{
				TenantID: c.TenantID, KnowledgeID: item.ID,
				OperationID: operationID(c.OperationID, item.ID), ActorID: c.ActorID, ExpectedVersion: item.Version,
				From: assetlifecycle.Active, To: target, Cause: c.Cause,
				EvidenceDigest: hex.EncodeToString(digest[:]),
			})
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		// Machine-generated KB text can contain the removed contribution.
		// Keep the user's description; rebuild only the derived profile later.
		return tx.Table("knowledge_bases").Where("id=? AND tenant_id=?", c.KBID, c.TenantID).
			Update("generated_profile", nil).Error
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// SQLite preserves historical CURRENT_TIMESTAMP text without the timezone and
// fractional suffix emitted by the Go driver. Compare the exact parsed instant
// first, then CAS using the original stored text; never round timestamps.
func knowledgeTimestampCAS(tx *gorm.DB, tenant uint64, id string, expected time.Time) (any, error) {
	if tx.Name() != "sqlite" {
		return expected, nil
	}
	var stored struct {
		UpdatedAt time.Time
		Token     string
	}
	result := tx.Raw("SELECT updated_at,CAST(updated_at AS TEXT) AS token FROM knowledges WHERE tenant_id=? AND id=?",
		tenant, id).Scan(&stored)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != 1 || !stored.UpdatedAt.Equal(expected) {
		return nil, journal.ErrConflict
	}
	return stored.Token, nil
}

func loadKnowledge(tx *gorm.DB, tenant uint64, kb string, item Selection) (*knowledge, error) {
	var row knowledge
	err := tx.Table("knowledges").Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id,tenant_id,knowledge_base_id,file_path,enable_status,parse_status,metadata,updated_at").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", item.ID, tenant, kb).
		Take(&row).Error
	if err != nil {
		return nil, err
	}
	if !row.UpdatedAt.Equal(item.UpdatedAt) {
		return nil, journal.ErrConflict
	}
	return &row, nil
}

func retainResources(tx *gorm.DB, tenant uint64, item Selection) (string, error) {
	ids := map[string]bool{}
	for _, r := range item.Resources {
		decoded, err := hex.DecodeString(r.SHA256)
		if r.ID == "" || r.Size < 0 || ids[r.ID] || err != nil || len(decoded) != sha256.Size {
			return "", ErrIncomplete
		}
		ids[r.ID] = true
		var row struct {
			ID          string
			Size        int64
			ContentHash string
		}
		if err := tx.Table("resources").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND tenant_id=? AND state='active' AND deleted_at IS NULL", r.ID, tenant).
			Take(&row).Error; err != nil {
			return "", err
		}
		if row.Size < 0 || (row.Size > 0 && row.Size != r.Size) {
			return "", ErrIncomplete
		}
		if row.ContentHash != "" && !strings.EqualFold(row.ContentHash, r.SHA256) {
			return "", ErrIncomplete
		}
	}
	var bound []struct{ ResourceID string }
	if err := tx.Table("resource_bindings").Select("DISTINCT resource_id").
		Where("tenant_id=? AND owner_type='knowledge' AND owner_id=?", tenant, item.ID).Find(&bound).Error; err != nil {
		return "", err
	}
	for _, r := range bound {
		if !ids[r.ResourceID] {
			return "", ErrIncomplete
		}
	}
	// A same-tenant object is not necessarily this document's resource. Reject
	// surplus receipts instead of silently retaining another document's bytes.
	// Legacy unbound originals must be enrolled before requesting trash.
	if len(bound) != len(ids) {
		return "", ErrIncomplete
	}
	encoded, err := json.Marshal(item.Resources)
	return string(encoded), err
}

func protectBindings(tx *gorm.DB, tenant uint64, record, knowledgeID string,
	receipts []ResourceReceipt,
) error {
	for _, r := range receipts {
		if err := tx.Exec(`INSERT INTO resource_bindings
(id,resource_id,tenant_id,owner_type,owner_id,relation,created_at)
VALUES(?,?,?,'knowledge_asset',?,'retained',?)`,
			uuid.NewString(), r.ID, tenant, record, time.Now().UTC()).Error; err != nil {
			return err
		}
		if err := tx.Table("resources").Where("id=? AND tenant_id=?", r.ID, tenant).
			Updates(map[string]any{"lifecycle": "persistent", "expires_at": nil}).Error; err != nil {
			return err
		}
		if err := revokeTrashedGrants(tx, tenant, knowledgeID, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// revokeTrashedGrants retires the capabilities minted through the document being
// trashed. It is scoped to the recorded origin, not the whole resource: bytes can
// be shared by several documents, and a grant recorded for another live document
// is still revalidated against that document's own current state, so revoking it
// here would only break a legitimate reader.
//
// Live redemption revalidation is the primary gate; this revocation is the
// durable half so a trashed origin stays denied even if a later restore, rename
// or binding change would otherwise make an old row match again.
//
// Rows with no recorded origin (legacy authority_version=0 capabilities) cannot
// be attributed to any document and are retired too — no redemption may honor
// them regardless, and leaving them live would leave an unattributable row for a
// resource whose origin was just trashed.
//
// Only when nothing else still claims the resource does it fall back to resource
// -wide revocation. Restore never un-revokes: a restored document re-renders and
// mints fresh authority.
func revokeTrashedGrants(tx *gorm.DB, tenant uint64, knowledgeID, resourceID string) error {
	now := time.Now().UTC()
	err := tx.Table("resource_access_grants").
		Where("resource_id=? AND revoked_at IS NULL", resourceID).
		Where("(owner_type='knowledge' AND owner_id=?) OR owner_type='' OR owner_id=''", knowledgeID).
		Update("revoked_at", now).Error
	if err != nil {
		return err
	}
	var live int64
	err = tx.Table("resource_bindings").
		Where("resource_id=? AND tenant_id=? AND owner_type<>'knowledge_asset'", resourceID, tenant).
		Where("owner_type<>'knowledge' OR owner_id<>?", knowledgeID).
		Count(&live).Error
	if err != nil {
		return err
	}
	if live > 0 {
		return nil
	}
	return tx.Table("resource_access_grants").
		Where("resource_id=? AND revoked_at IS NULL", resourceID).
		Update("revoked_at", now).Error
}

func suppress(tx *gorm.DB, row *knowledge, record string) error {
	metadata := map[string]any{}
	if row.Metadata != "" {
		if err := json.Unmarshal([]byte(row.Metadata), &metadata); err != nil {
			return err
		}
	}
	ds, _ := metadata["datasource_id"].(string)
	external, _ := metadata["external_id"].(string)
	if stable, ok := metadata["sink_external_id"].(string); ok && stable != "" {
		external = stable
	}
	if ds == "" {
		return nil
	}
	if external == "" {
		return fmt.Errorf("source identity missing: %w", ErrIncomplete)
	}
	return tx.Exec(`INSERT INTO knowledge_sync_suppressions
(tenant_id,data_source_id,external_id,knowledge_id,trash_record_id,created_at)
VALUES(?,?,?,?,?,?) ON CONFLICT(tenant_id,data_source_id,external_id) DO UPDATE SET
knowledge_id=excluded.knowledge_id,trash_record_id=excluded.trash_record_id,
created_at=excluded.created_at,released_at=NULL`,
		row.TenantID, ds, external, row.ID, record, time.Now().UTC()).Error
}

type wikiRetentionPage struct {
	ID      string
	Version int
}

func cleanRecycleSession(tx *gorm.DB) (*gorm.DB, error) {
	if tx == nil || tx.Statement == nil {
		return nil, errors.New("invalid Wiki retention database")
	}
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return tx.Session(&gorm.Session{NewDB: true, Context: ctx, Initialized: true}).Session(&gorm.Session{}), nil
}

func querySingleBool(clean *gorm.DB, query string) (value bool, readErr error) {
	if clean == nil || clean.Statement == nil || clean.Statement.Context == nil {
		return false, errors.New("invalid Wiki capability probe context")
	}
	if err := clean.Statement.Context.Err(); err != nil {
		return false, err
	}
	rows, err := clean.Session(&gorm.Session{NewDB: true}).Raw(query).Rows()
	if err != nil {
		return false, err
	}
	if rows == nil {
		return false, errors.New("Wiki capability probe dependency unavailable")
	}
	defer func() { readErr = errors.Join(readErr, rows.Close()) }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, sql.ErrNoRows
	}
	if err := rows.Scan(&value); err != nil {
		return false, err
	}
	if rows.Next() {
		return false, errors.New("ambiguous Wiki capability probe result")
	}
	return value, rows.Err()
}

func hasWikiProvenanceTable(clean *gorm.DB) (bool, error) {
	switch clean.Name() {
	case "postgres":
		return querySingleBool(clean, "SELECT to_regclass('wiki_mcp_provenance') IS NOT NULL")
	case "sqlite":
		return querySingleBool(clean, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='wiki_mcp_provenance')")
	default:
		return false, fmt.Errorf("unsupported Wiki provenance backend: %s", clean.Name())
	}
}

func hasSoftJSONCapability(clean *gorm.DB) (bool, error) {
	switch clean.Name() {
	case "postgres":
		return querySingleBool(clean, "SELECT to_regprocedure('pg_catalog.pg_input_is_valid(text,text)') IS NOT NULL")
	case "sqlite":
		return querySingleBool(clean, `SELECT json_valid('{"a":1}')=1 AND json_type('{"a":1}')='object' AND (SELECT count(*) FROM json_each('{"a":1}'))=1`)
	default:
		return false, fmt.Errorf("unsupported Wiki JSON capability backend: %s", clean.Name())
	}
}

func scanRetentionPages(clean *gorm.DB, query string, args ...any) (pages []wikiRetentionPage, readErr error) {
	if clean == nil || clean.Statement == nil || clean.Statement.Context == nil {
		return nil, errors.New("invalid Wiki retention scan context")
	}
	if err := clean.Statement.Context.Err(); err != nil {
		return nil, err
	}
	rows, err := clean.Session(&gorm.Session{NewDB: true}).Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("Wiki retention scan dependency unavailable")
	}
	defer func() { readErr = errors.Join(readErr, rows.Close()) }()
	for rows.Next() {
		var page wikiRetentionPage
		if err := rows.Scan(&page.ID, &page.Version); err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	return pages, rows.Err()
}

func retainWikiContributions(tx *gorm.DB, tenant uint64, kbID, knowledgeID, record string) error {
	clean, err := cleanRecycleSession(tx)
	if err != nil {
		return err
	}
	normalized, err := wikiref.KnowledgeIDSQL(clean.Name(), "source")
	if err != nil {
		return err
	}
	sources, err := wikiref.SourceArraySQL(clean.Name(), "p")
	if err != nil {
		return err
	}
	expand := `json_each(` + sources + `) source`
	if clean.Name() == "postgres" {
		expand = `jsonb_array_elements_text(` + sources + `) source(id)`
	}
	sourceRefPredicate := "EXISTS(SELECT 1 FROM " + expand + " WHERE " + normalized + "=?)"

	hasProvenance, err := hasWikiProvenanceTable(clean)
	if err != nil {
		return err
	}

	var pages []wikiRetentionPage
	if !hasProvenance {
		// Explicit legacy/minimal partial-schema compatibility only when the
		// catalog probe cleanly confirmed wiki_mcp_provenance does not exist.
		pages, err = scanRetentionPages(clean,
			"SELECT p.id,p.version FROM wiki_pages p WHERE p.tenant_id=? AND "+sourceRefPredicate+" ORDER BY p.id",
			tenant, knowledgeID)
		if err != nil {
			return err
		}
	} else {
		softJSON, err := hasSoftJSONCapability(clean)
		if err != nil {
			return err
		}
		if softJSON {
			validSQL, err := wikiref.ProducerSourcesValidSQL(clean.Name(), "mp", true)
			if err != nil {
				return err
			}
			containsSQL, err := wikiref.ProducerSourcesContainsKeySQL(clean.Name(), "mp", true)
			if err != nil {
				return err
			}
			// Join strictly on PK mp.page_id=p.id so mismatched mp.tenant_id or
			// mp.knowledge_base_id is never silently dropped. Conservative
			// malformed/mismatched retention is bounded to candidate pages in
			// (p.tenant_id, p.knowledge_base_id=kbID).
			query := `SELECT p.id,p.version FROM wiki_pages p
WHERE p.tenant_id=? AND (
 (` + sourceRefPredicate + `)
 OR EXISTS(
  SELECT 1 FROM wiki_mcp_provenance mp
  WHERE mp.page_id=p.id AND (
   (` + containsSQL + `)
   OR (p.knowledge_base_id=? AND (
    mp.tenant_id IS NULL OR mp.tenant_id<>p.tenant_id
    OR mp.knowledge_base_id IS NULL OR mp.knowledge_base_id<>p.knowledge_base_id
    OR NOT (` + validSQL + `)
   ))
  )
 )
) ORDER BY p.id`
			pages, err = scanRetentionPages(clean, query, tenant, knowledgeID, knowledgeID, kbID)
			if err != nil {
				return err
			}
		} else {
			pages, err = retainWikiContributionsGoFallback(clean, tenant, kbID, knowledgeID, sourceRefPredicate)
			if err != nil {
				return err
			}
		}
	}

	for _, page := range pages {
		if err := tx.Exec(`INSERT INTO knowledge_asset_wiki_holds
(tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at) VALUES(?,?,?,?,?,?)`,
			tenant, page.ID, record, knowledgeID, page.Version, time.Now().UTC()).Error; err != nil {
			return err
		}
	}
	return nil
}

// retainWikiContributionsGoFallback handles backends lacking soft SQL JSON
// parsing (e.g. PostgreSQL < 16 without pg_input_is_valid) with zero unavailable
// SQL function references, zero raw SQL JSON casts, and SQL-bounded payload
// transport (never shipping > 256 KiB source_versions over the wire).
func retainWikiContributionsGoFallback(
	clean *gorm.DB, tenant uint64, kbID, knowledgeID, sourceRefPredicate string,
) (out []wikiRetentionPage, readErr error) {
	byID := map[string]wikiRetentionPage{}
	refPages, err := scanRetentionPages(clean,
		"SELECT p.id,p.version FROM wiki_pages p WHERE p.tenant_id=? AND "+sourceRefPredicate+" ORDER BY p.id",
		tenant, knowledgeID)
	if err != nil {
		return nil, err
	}
	for _, p := range refPages {
		byID[p.ID] = p
	}
	sizeExpr := "length(CAST(mp.source_versions AS BLOB))"
	if clean.Name() == "postgres" {
		sizeExpr = "octet_length(mp.source_versions)"
	}
	query := `SELECT p.id,p.version,p.tenant_id,p.knowledge_base_id,
 mp.tenant_id,mp.knowledge_base_id,
 ` + sizeExpr + ` AS source_bytes,
 CASE WHEN ` + sizeExpr + ` BETWEEN 1 AND ? THEN mp.source_versions ELSE NULL END AS source_versions
FROM wiki_pages p
JOIN wiki_mcp_provenance mp ON mp.page_id=p.id
WHERE p.tenant_id=? ORDER BY p.id`
	rows, err := clean.Session(&gorm.Session{NewDB: true}).Raw(query, wikiref.ProducerSourcesMaxBytes, tenant).Rows()
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("Wiki retention provenance dependency unavailable")
	}
	defer func() { readErr = errors.Join(readErr, rows.Close()) }()
	for rows.Next() {
		var (
			id, pageKB            string
			mpKB, raw             sql.NullString
			version               int
			pageTenant            uint64
			mpTenant, sourceBytes sql.NullInt64
		)
		if err := rows.Scan(&id, &version, &pageTenant, &pageKB, &mpTenant, &mpKB, &sourceBytes, &raw); err != nil {
			return nil, err
		}
		var (
			parsed   map[string]string
			parseErr error
		)
		if !sourceBytes.Valid || sourceBytes.Int64 < 1 || sourceBytes.Int64 > wikiref.ProducerSourcesMaxBytes || !raw.Valid {
			parseErr = wikiref.ErrInvalidProducerSources
		} else {
			parsed, parseErr = wikiref.ParseProducerSources(raw.String)
		}
		if parseErr == nil && parsed[knowledgeID] != "" {
			byID[id] = wikiRetentionPage{ID: id, Version: version}
			continue
		}
		mismatched := !mpTenant.Valid || mpTenant.Int64 < 0 || uint64(mpTenant.Int64) != pageTenant ||
			!mpKB.Valid || mpKB.String != pageKB
		if pageKB == kbID && (mismatched || parseErr != nil) {
			byID[id] = wikiRetentionPage{ID: id, Version: version}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out = make([]wikiRetentionPage, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func verifyPersonalContainerGrant(
	tx *gorm.DB, c TrashCommand, kbID string, tenantID uint64,
	kbUpdatedAt time.Time, items []Selection,
) error {
	var container struct {
		ID              string
		TenantID        uint64
		KnowledgeBaseID string
		ActorID         string
		OperationID     string
		Status          string
		GrantID         string
		KBUpdatedAt     time.Time
		TrashedAt       time.Time
		RestoredAt      *time.Time
		DocumentCount   int
		ManifestDigest  string
	}
	if err := tx.Table("knowledge_base_trash_records").Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id,tenant_id,knowledge_base_id,actor_id,operation_id,status,grant_id,"+
			"kb_updated_at,trashed_at,restored_at,document_count,manifest_digest").
		Where("tenant_id=? AND knowledge_base_id=? AND actor_id=? AND operation_id=?",
			tenantID, kbID, c.ActorID, c.OperationID).Take(&container).Error; err != nil {
		return ErrPersonalContainerGrantInvalid
	}
	if container.Status != "trashed" || container.RestoredAt != nil || container.DocumentCount != len(items) ||
		container.TrashedAt.IsZero() {
		return ErrPersonalContainerGrantInvalid
	}
	var grant struct {
		ID                  string
		TenantID            uint64
		KnowledgeBaseID     string
		OwnerID             string
		KBUpdatedAt         time.Time
		ManifestDigest      string
		QualificationDigest string
		DocumentCount       int
	}
	if err := tx.Table("knowledge_base_personal_recovery_grants").Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id,tenant_id,knowledge_base_id,owner_id,kb_updated_at,manifest_digest,"+
			"qualification_digest,document_count").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND owner_id=?",
			container.GrantID, tenantID, kbID, c.ActorID).Take(&grant).Error; err != nil {
		return ErrPersonalContainerGrantInvalid
	}
	if grant.ID != container.GrantID || grant.DocumentCount != len(items) ||
		!grant.KBUpdatedAt.Equal(container.KBUpdatedAt) || grant.KBUpdatedAt.IsZero() ||
		!grant.KBUpdatedAt.Equal(kbUpdatedAt) ||
		grant.ManifestDigest == "" || grant.ManifestDigest != container.ManifestDigest ||
		grant.QualificationDigest == "" {
		return ErrPersonalContainerGrantInvalid
	}
	digest, err := PersonalContainerManifestDigest(tenantID, kbID, c.ActorID, items)
	if err != nil || digest != container.ManifestDigest {
		return ErrPersonalContainerGrantInvalid
	}
	return nil
}

func verifyPersonalContainerGrantSQLite(
	tx *gorm.DB, c TrashCommand, kbID string, tenantID uint64, items []Selection,
) error {
	var container struct {
		ID             string
		Status         string
		GrantID        string
		DocumentCount  int
		ManifestDigest string
		KBUpdatedAt    time.Time
		RestoredAt     *time.Time
	}
	if err := tx.Table("knowledge_base_trash_records").
		Select("id,status,grant_id,document_count,manifest_digest,kb_updated_at,restored_at").
		Where("tenant_id=? AND knowledge_base_id=? AND actor_id=? AND operation_id=?",
			tenantID, kbID, c.ActorID, c.OperationID).Take(&container).Error; err != nil {
		return ErrPersonalContainerGrantInvalid
	}
	if container.Status != "trashed" || container.RestoredAt != nil || container.DocumentCount != len(items) ||
		container.KBUpdatedAt.IsZero() {
		return ErrPersonalContainerGrantInvalid
	}
	var grant struct {
		ID                  string
		KBUpdatedAt         time.Time
		ManifestDigest      string
		QualificationDigest string
		DocumentCount       int
	}
	if err := tx.Table("knowledge_base_personal_recovery_grants").
		Select("id,kb_updated_at,manifest_digest,qualification_digest,document_count").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND owner_id=?",
			container.GrantID, tenantID, kbID, c.ActorID).Take(&grant).Error; err != nil {
		return ErrPersonalContainerGrantInvalid
	}
	if grant.ID != container.GrantID || grant.DocumentCount != len(items) ||
		!grant.KBUpdatedAt.Equal(container.KBUpdatedAt) || grant.KBUpdatedAt.IsZero() ||
		grant.ManifestDigest == "" || grant.ManifestDigest != container.ManifestDigest ||
		grant.QualificationDigest == "" {
		return ErrPersonalContainerGrantInvalid
	}
	digest, err := PersonalContainerManifestDigest(tenantID, kbID, c.ActorID, items)
	if err != nil || digest != container.ManifestDigest {
		return ErrPersonalContainerGrantInvalid
	}
	return nil
}
