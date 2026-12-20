package recycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrRebuildRequired keeps a restoring asset closed until its indexes are ready.
var ErrRebuildRequired = errors.New("asset restoration requires verified current indexes")

// RestoreCommand is produced after current permission/source/storage validation.
// These authority facts must never be populated directly from an HTTP body.
type RestoreCommand struct {
	TenantID                       uint64
	KBID                           string
	ActorID                        string
	RecordID                       string
	OperationID                    string
	ExpectedVersion                int64
	SpaceAdministrator             bool
	EnterpriseRestoreAdministrator bool
	// ManifestDigest binds an exact successful storage/hash verification.
	ManifestDigest  string
	IndexesVerified bool
}

// BeginRestore durably enters the invisible restoring state. It does not
// un-delete the knowledge, reopen links, or remove any resource retention.
func (s *Store) BeginRestore(ctx context.Context, c RestoreCommand) (*journal.Event, error) {
	var event *journal.Event
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		record, err := loadRestoreRecord(tx, c)
		if err != nil {
			return err
		}
		if err := authorizeRestore(tx, c, record); err != nil {
			return err
		}
		transition := restoreTransition(c, record, assetlifecycle.Trashed, assetlifecycle.Restoring)
		event, err = journal.New(tx).Commit(ctx, transition)
		return err
	})
	return event, err
}

// FinishRestore atomically publishes the same identity only after the caller
// revalidates source permission, immutable bytes and current indexing/model.
func (s *Store) FinishRestore(ctx context.Context, c RestoreCommand) (*journal.Event, error) {
	if !c.IndexesVerified {
		return nil, ErrRebuildRequired
	}
	var event *journal.Event
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		record, err := loadRestoreRecord(tx, c)
		if err != nil {
			return err
		}
		if err := authorizeRestore(tx, c, record); err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(record.Manifest))
		if c.ManifestDigest != hex.EncodeToString(digest[:]) {
			return ErrIncomplete
		}
		var original knowledge
		if err = json.Unmarshal([]byte(record.Snapshot), &original); err != nil {
			return err
		}
		if original.ID != record.KnowledgeID || original.KnowledgeBaseID != c.KBID || original.TenantID != c.TenantID {
			return journal.ErrConflict
		}
		// No fallback to another KB, source identity, folder or uploader.
		var current struct{ ID string }
		if err = tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("tenant_id=? AND id=? AND deleted_at IS NULL", c.TenantID, c.KBID).Take(&current).Error; err != nil {
			return err
		}
		// The lifecycle becomes active before updating its row, inside the same
		// transaction. Thus the DB write guard remains strict for every worker;
		// no visible intermediate state can escape before the transaction commit.
		transition := restoreTransition(c, record, assetlifecycle.Restoring, assetlifecycle.Active)
		event, err = journal.New(tx).Commit(ctx, transition)
		if err != nil {
			return err
		}
		if record.RestoredAt != nil {
			return nil
		}
		stamp, err := knowledgeTimestampCAS(tx, c.TenantID, original.ID, original.UpdatedAt)
		if err != nil {
			return err
		}
		changed := tx.Table("knowledges").Where("tenant_id=? AND id=? AND knowledge_base_id=? AND updated_at=?",
			c.TenantID, original.ID, c.KBID, stamp).
			Updates(map[string]any{"deleted_at": nil, "enable_status": original.EnableStatus})
		if changed.Error != nil {
			return changed.Error
		}
		if changed.RowsAffected != 1 {
			return journal.ErrConflict
		}
		if err = tx.Table("knowledge_sync_suppressions").
			Where("tenant_id=? AND trash_record_id=? AND released_at IS NULL",
				c.TenantID, record.ID).Update("released_at", time.Now().UTC()).Error; err != nil {
			return err
		}
		return tx.Model(&TrashRecord{}).Where("tenant_id=? AND id=?", c.TenantID, record.ID).
			Update("restored_at", time.Now().UTC()).Error
	})
	return event, err
}

func loadRestoreRecord(tx *gorm.DB, c RestoreCommand) (*TrashRecord, error) {
	if c.TenantID == 0 || c.KBID == "" || c.ActorID == "" || c.RecordID == "" ||
		c.OperationID == "" || c.ExpectedVersion < 1 {
		return nil, errors.New("invalid restore command")
	}
	var record TrashRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("tenant_id=? AND knowledge_base_id=? AND id=?", c.TenantID, c.KBID, c.RecordID).Take(&record).Error
	return &record, err
}

func restoreTransition(c RestoreCommand, r *TrashRecord, from, to assetlifecycle.State) journal.Command {
	digest := sha256.Sum256([]byte(r.Snapshot + r.Manifest))
	return journal.Command{
		TenantID: c.TenantID, KnowledgeID: r.KnowledgeID, ActorID: c.ActorID,
		OperationID: operationID(c.OperationID, r.KnowledgeID+":"+string(to)), ExpectedVersion: c.ExpectedVersion,
		From: from, To: to, Cause: assetlifecycle.UserTrash, EvidenceDigest: hex.EncodeToString(digest[:]),
	}
}

func authorizeRestore(tx *gorm.DB, c RestoreCommand, record *TrashRecord) error {
	p := assetlifecycle.DefaultPolicy()
	var configured struct{ Settings string }
	err := tx.Table("knowledge_asset_policies").Where("tenant_id=? AND knowledge_base_id=?", c.TenantID, c.KBID).
		Take(&configured).Error
	if err == nil {
		if err = json.Unmarshal([]byte(configured.Settings), &p); err != nil {
			return err
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	window, err := p.RestoreWindowAt(record.TrashedAt, time.Now().UTC())
	if err != nil {
		return err
	}
	switch window {
	case assetlifecycle.EmployeeWindow:
		if c.ActorID != record.ActorID && !c.SpaceAdministrator && !c.EnterpriseRestoreAdministrator {
			return errors.New("restore authority required")
		}
	case assetlifecycle.AdminWindow:
		if !c.EnterpriseRestoreAdministrator {
			return errors.New("enterprise restore authority required")
		}
	default:
		return errors.New("asset requires disposition review")
	}
	return nil
}
