package types

import (
	"context"
	"fmt"
	"time"
)

// KnowledgeIngestionRecord is server-owned provenance, independent of source
// metadata and publication receipts. Empty historical fields mean unknown.
type KnowledgeIngestionRecord struct {
	TenantID         uint64    `json:"tenant_id"`
	KnowledgeBaseID  string    `json:"knowledge_base_id"`
	Method           string    `json:"method"`
	Trigger          string    `json:"trigger"`
	InitiatorUserID  string    `json:"initiator_user_id,omitempty"`
	APIKeyID         uint64    `json:"api_key_id,omitempty"`
	APIKeyName       string    `json:"api_key_name,omitempty"`
	DataSourceID     string    `json:"datasource_id,omitempty"`
	DataSourceName   string    `json:"datasource_name,omitempty"`
	OwnerUserID      string    `json:"owner_user_id,omitempty"`
	AuthorizedUserID string    `json:"authorized_user_id,omitempty"`
	SyncLogID        string    `json:"sync_log_id,omitempty"`
	TaskID           string    `json:"task_id,omitempty"`
	SyncedAt         time.Time `json:"synced_at"`
}

type KnowledgeIngestion struct {
	KnowledgeIngestionRecord
	Initiator      *KnowledgeSubmitter `json:"initiator,omitempty"`
	Owner          *KnowledgeSubmitter `json:"owner,omitempty"`
	AuthorizedUser *KnowledgeSubmitter `json:"authorized_user,omitempty"`
}

type ingestionContextKey struct{}

// WithKnowledgeIngestion is internal context, never decoded from HTTP metadata.
func WithKnowledgeIngestion(ctx context.Context, record KnowledgeIngestionRecord) context.Context {
	return context.WithValue(ctx, ingestionContextKey{}, record)
}

func (k *Knowledge) captureIngestion(ctx context.Context) error {
	r, scoped := ctx.Value(ingestionContextKey{}).(KnowledgeIngestionRecord)
	if scoped && (r.TenantID != k.TenantID || r.KnowledgeBaseID != k.KnowledgeBaseID) {
		return fmt.Errorf("ingestion provenance scope mismatch")
	}
	if !scoped {
		i := TaskInitiatorFromContext(ctx)
		r = KnowledgeIngestionRecord{TenantID: k.TenantID, KnowledgeBaseID: k.KnowledgeBaseID,
			Method: "background", Trigger: "system", APIKeyID: i.APIKeyID, APIKeyName: i.APIKeyName}
		// A worker UserID alone is not proof of a web submission.
		fields, _ := k.Metadata.Map()
		if person, ok := fields["submitter"].(map[string]string); ok {
			r.InitiatorUserID = person["user_id"]
		} else if person, ok := fields["submitter"].(map[string]interface{}); ok {
			r.InitiatorUserID, _ = person["user_id"].(string)
		}
		if i.APIKeyID != 0 {
			r.Method = "api_mcp"
			r.Trigger = "api"
		} else if r.InitiatorUserID != "" {
			r.Method = "manual_upload"
			r.Trigger = "manual"
		}
	}
	if r.Trigger == "schedule" {
		r.InitiatorUserID = ""
	}
	if IsSyntheticUserID(r.InitiatorUserID) {
		r.InitiatorUserID = ""
	}
	if r.SyncedAt.IsZero() {
		r.SyncedAt = time.Now().UTC()
	}
	k.IngestionRecord = &r
	return nil
}
