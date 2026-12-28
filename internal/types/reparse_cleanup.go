package types

import (
	"context"
	"errors"
	"time"
)

// ErrReparseCleanupReview signals a cleanup that needs reconciliation.
var ErrReparseCleanupReview = errors.New("reparse cleanup requires review")

// ErrReparseCleanupBusy signals that bounded cleanup admission lost its lock
// wait before any persistent change; callers may retry later.
var ErrReparseCleanupBusy = errors.New("reparse cleanup busy")

// WikiMaxFailRetries is the in-batch failure budget for a wiki ingest op.
// A pending row outside 0..WikiMaxFailRetries cannot be evidence of ordinary
// unfinished work. The wiki service and reparse admission share this value.
const WikiMaxFailRetries = 5

// KnowledgeReparseCleanup is internal evidence, never an HTTP response. The
// original task rows survive in OriginalOps even after their guarded removal.
type KnowledgeReparseCleanup struct {
	ID                string `gorm:"primaryKey;size:64"`
	Owner             string `gorm:"size:36;not null"`
	ActorID           string `gorm:"size:36;not null"`
	TenantID          uint64 `gorm:"not null;uniqueIndex:reparse_generation;uniqueIndex:reparse_request"`
	KnowledgeID       string `gorm:"size:36;not null;uniqueIndex:reparse_generation;uniqueIndex:reparse_request"`
	KnowledgeBaseID   string `gorm:"size:36;not null"`
	Attempt           int    `gorm:"not null;uniqueIndex:reparse_generation"`
	Snapshot          string `gorm:"size:64;not null"`
	RequestKey        string `gorm:"size:64;not null;uniqueIndex:reparse_request"`
	Fingerprint       string `gorm:"size:64;not null"`
	TargetAttempt     int    `gorm:"not null;default:0"`
	TargetRoot        string `gorm:"size:64;not null;default:''"`
	TaskID            string `gorm:"size:128;not null;default:''"`
	TaskQueue         string `gorm:"size:64;not null;default:''"`
	TaskPayload       []byte `gorm:"type:bytea"`
	DispatchState     string `gorm:"size:16;not null;default:'not_ready'"`
	ExecutionState    string `gorm:"size:16;not null;default:'unclaimed'"`
	ExecutionOwner    string `gorm:"size:36;not null;default:''"`
	LifecycleVersion  int64  `gorm:"not null;default:0"`
	OriginalKnowledge JSON   `gorm:"type:jsonb;not null"`

	SourceProof string `gorm:"size:64;not null"`
	StorageSize int64  `gorm:"not null"`
	OriginalOps JSON   `gorm:"type:jsonb;not null"`
	State       string `gorm:"size:32;not null"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TableName returns the durable cleanup receipt table.
func (KnowledgeReparseCleanup) TableName() string { return "knowledge_reparse_cleanups" }

// ReparseOriginalOp keeps the database-returned payload bytes independently of
// JSONB normalization of the surrounding journal document.
type ReparseOriginalOp struct {
	Row          TaskPendingOp `json:"row"`
	PayloadBytes []byte        `json:"payload_bytes"`
}

type reparseRequestKey struct{}

// WithReparseRequestKey binds a logical reparse request to the context.
func WithReparseRequestKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, reparseRequestKey{}, key)
}

// ReparseRequestKey returns the context-bound logical request key.
func ReparseRequestKey(ctx context.Context) string {
	key, _ := ctx.Value(reparseRequestKey{}).(string)
	return key
}
