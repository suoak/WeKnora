// Package journal provides the transactional state/event primitive. It is not a
// user-facing lifecycle service: callers must authorize the exact asset and
// persist retention, recovery and source-suppression records in the same outer
// transaction before calling Commit. No production route uses it yet.
package journal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Journal conflicts distinguish stale versions from changed idempotent commands.
var (
	ErrConflict       = errors.New("asset lifecycle version conflict")
	ErrReplayMismatch = errors.New("asset lifecycle idempotency key reused for another request")
)

// Record is the current asset state and optimistic concurrency version.
type Record struct {
	TenantID    uint64               `gorm:"primaryKey;autoIncrement:false"`
	KnowledgeID string               `gorm:"primaryKey;size:36"`
	State       assetlifecycle.State `gorm:"size:24;not null"`
	Version     int64                `gorm:"not null"`
	UpdatedAt   time.Time
}

// TableName pins the lifecycle table name.
func (Record) TableName() string { return "knowledge_asset_lifecycles" }

// Event is the committed immutable receipt for one asset state transition.
type Event struct {
	TenantID    uint64               `gorm:"primaryKey;autoIncrement:false"`
	OperationID string               `gorm:"primaryKey;size:64"`
	KnowledgeID string               `gorm:"size:36;not null"`
	ActorID     string               `gorm:"size:64;not null"`
	RequestHash string               `gorm:"size:64;not null"`
	FromState   assetlifecycle.State `gorm:"size:24;not null"`
	ToState     assetlifecycle.State `gorm:"size:24;not null"`
	FromVersion int64                `gorm:"not null"`
	ToVersion   int64                `gorm:"not null"`
	Cause       assetlifecycle.Cause `gorm:"size:32;not null"`
	CreatedAt   time.Time
}

// TableName pins the lifecycle event table name.
func (Event) TableName() string { return "knowledge_asset_events" }

// Command binds one asset transition to its actor and evidence. OperationID is
// per asset operation; a multi-asset API request must allocate
// deterministic child operation IDs and wrap all commits in one transaction.
type Command struct {
	TenantID        uint64
	KnowledgeID     string
	OperationID     string
	ActorID         string
	ExpectedVersion int64
	From            assetlifecycle.State
	To              assetlifecycle.State
	Cause           assetlifecycle.Cause
	// Digest binds policy, authorization, retention and recovery snapshots to
	// this operation without duplicating sensitive body data in its event.
	EvidenceDigest string
}

// Repository commits lifecycle state and receipts in the same transaction.
type Repository struct{ db *gorm.DB }

// New uses a database or an existing outer resource-protection transaction.
func New(db *gorm.DB) *Repository { return &Repository{db: db} }

// Commit supports optimistic concurrency and exact replay. A failed event
// insert rolls back its state CAS. A caller can pass an outer transaction to
// New to atomically include resource protection before the state change.
func (r *Repository) Commit(ctx context.Context, c Command) (*Event, error) {
	return r.commit(ctx, c, false)
}

// CommitReparse advances only the processing generation of an active asset.
// It is an internal primitive: the caller must hold the exact KB/document
// parents and persist its authorized cleanup intent in the same transaction.
// It grants neither a source read nor permission to run or repeat external IO.
func (r *Repository) CommitReparse(ctx context.Context, c Command) (*Event, error) {
	if c.From != assetlifecycle.Active || c.To != assetlifecycle.Active || c.Cause != assetlifecycle.ReparseCleanup {
		return nil, errors.New("invalid reparse lifecycle command")
	}
	return r.commit(ctx, c, true)
}

func (r *Repository) commit(ctx context.Context, c Command, reparse bool) (*Event, error) {
	if c.TenantID == 0 || len(c.KnowledgeID) == 0 || len(c.KnowledgeID) > 36 ||
		len(c.OperationID) == 0 || len(c.OperationID) > 64 || len(c.ActorID) == 0 || len(c.ActorID) > 64 ||
		c.ExpectedVersion < 0 || c.ExpectedVersion == 1<<63-1 ||
		!c.Cause.Valid() || (!reparse && !assetlifecycle.TransitionAllowed(c.From, c.To)) {
		return nil, errors.New("invalid asset lifecycle command")
	}
	if raw, err := hex.DecodeString(c.EvidenceDigest); err != nil || len(raw) != sha256.Size {
		return nil, errors.New("asset lifecycle evidence digest required")
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(encoded)
	hash := hex.EncodeToString(digest[:])
	var event Event
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var previous Event
		err := tx.Where("tenant_id = ? AND operation_id = ?", c.TenantID, c.OperationID).First(&previous).Error
		if err == nil {
			if previous.RequestHash != hash {
				return ErrReplayMismatch
			}
			event = previous
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		// First mutation can initialize only an active version-zero asset.
		// This primitive deliberately does not infer existence or permission
		// from this insert; the outer service must verify a live exact binding.
		if c.ExpectedVersion == 0 {
			if c.From != assetlifecycle.Active {
				return ErrConflict
			}
			initial := Record{TenantID: c.TenantID, KnowledgeID: c.KnowledgeID, State: assetlifecycle.Active}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&initial).Error; err != nil {
				return err
			}
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		updated := tx.Model(&Record{}).
			Where("tenant_id = ? AND knowledge_id = ? AND state = ? AND version = ?",
				c.TenantID, c.KnowledgeID, c.From, c.ExpectedVersion).
			Updates(map[string]any{"state": c.To, "version": c.ExpectedVersion + 1, "updated_at": now})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrConflict
		}
		event = Event{
			TenantID: c.TenantID, OperationID: c.OperationID, KnowledgeID: c.KnowledgeID,
			ActorID: c.ActorID, RequestHash: hash, FromState: c.From, ToState: c.To,
			FromVersion: c.ExpectedVersion, ToVersion: c.ExpectedVersion + 1, Cause: c.Cause, CreatedAt: now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return fmt.Errorf("record asset lifecycle event: %w", err)
		}
		return nil
	})
	if err != nil {
		// Two deliveries can both miss the initial event read. Resolve the
		// winner's committed receipt after a lost CAS or operation-key race.
		var previous Event
		lookupErr := r.db.WithContext(ctx).
			Where("tenant_id = ? AND operation_id = ?", c.TenantID, c.OperationID).First(&previous).Error
		if lookupErr == nil {
			if previous.RequestHash != hash {
				return nil, ErrReplayMismatch
			}
			return &previous, nil
		}
		return nil, err
	}
	return &event, nil
}
