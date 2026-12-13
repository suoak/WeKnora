package types

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// KnowledgeHistoricalPersonEvidence freezes a scoped historical relationship.
// It grants no membership or current execution identity.
type KnowledgeHistoricalPersonEvidence struct {
	TenantID              uint64    `json:"tenant_id" gorm:"primaryKey;autoIncrement:false"`
	KnowledgeID           string    `json:"knowledge_id" gorm:"primaryKey;type:varchar(36)"`
	UserID                string    `json:"user_id"`
	OriginKnowledgeBaseID string    `json:"origin_knowledge_base_id"`
	NameSnapshot          string    `json:"name_snapshot"`
	IdentityKind          string    `json:"identity_kind"`
	AuditSnapshot         JSON      `json:"audit_snapshot" gorm:"type:json"`
	AuditRecordSHA256     string    `json:"audit_record_sha256"`
	RecordedAt            time.Time `json:"recorded_at"`
}

// TableName keeps evidence independent of original document and attribution hashes.
func (KnowledgeHistoricalPersonEvidence) TableName() string {
	return "knowledge_historical_person_evidence"
}

// ValidFor requires a KB creation audit bound to this exact document's supplement.
func (e *KnowledgeHistoricalPersonEvidence) ValidFor(h *KnowledgeHistoricalAttribution, created time.Time) bool {
	if e == nil || h == nil || !h.ValidFor(e.TenantID) || h.Basis != "kb_creation_audit" ||
		e.KnowledgeID != h.KnowledgeID || e.UserID != h.UserID ||
		e.OriginKnowledgeBaseID != h.OriginKnowledgeBaseID || strings.TrimSpace(e.NameSnapshot) == "" ||
		(e.IdentityKind != "user" && e.IdentityKind != "test_account") || e.RecordedAt.IsZero() || created.IsZero() {
		return false
	}
	hash, err := hex.DecodeString(e.AuditRecordSHA256)
	if err != nil || len(hash) != 32 {
		return false
	}
	var audit AuditLog
	if json.Unmarshal(e.AuditSnapshot, &audit) != nil || audit.ID == 0 || audit.TenantID != e.TenantID ||
		audit.ActorUserID != e.UserID || audit.Action != AuditActionKBCreated ||
		audit.ScopeType != "knowledge_base" || audit.ScopeID != e.OriginKnowledgeBaseID ||
		audit.TargetType != "knowledge_base" || audit.TargetID != e.OriginKnowledgeBaseID ||
		(audit.Outcome != AuditOutcomeSuccess && audit.Outcome != AuditOutcomeAccepted) ||
		audit.CreatedAt.IsZero() || audit.CreatedAt.After(created) || audit.CreatedAt.After(e.RecordedAt) {
		return false
	}
	details, err := audit.Details.Map()
	if err != nil {
		return false
	}
	// This recovery path accepts authenticated web creation audits only.
	// API compatibility actors cannot establish a historical user relationship.
	for _, key := range []string{"api_key_id", "api_key_name"} {
		if value, exists := details[key]; exists && value != nil && value != "" {
			return false
		}
	}
	for _, id := range h.SourceAuditIDs {
		if id == audit.ID {
			return true
		}
	}
	return false
}
