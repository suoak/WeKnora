package types

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Stable resource reference and lifecycle constants.
const (
	ResourceScheme              = "resource://"
	ResourceHandleLength        = 22
	ResourceStateActive         = "active"
	ResourceStateDeleted        = "deleted"
	ResourceLifecyclePersistent = "persistent"
	ResourceLifecycleTemporary  = "temporary"
)

// Resource binding owner types. A binding is a claim on a stored object: the
// bytes live as long as at least one owner still claims them, which is what
// lets a chat answer be saved into the knowledge base without copying its
// files, and lets either copy be deleted without breaking the other.
const (
	ResourceOwnerKnowledge         = "knowledge"
	ResourceOwnerMessage           = "message"
	ResourceOwnerTemporaryDocument = "temporary_document"
	// ResourceOwnerSystemTask marks a worker-rendered object that no document
	// or message claims. The recorded owner id is the resource itself, so the
	// capability is attributable to one unbound temporary object only.
	ResourceOwnerSystemTask = "system_task"
)

// Resource binding relations describe why an owner claims a resource.
const (
	ResourceRelationSourceFile     = "source_file"
	ResourceRelationExtractedImage = "extracted_image"
	ResourceRelationArtifact       = "artifact"
	ResourceRelationAttachment     = "attachment"
)

// ResourceGrantAuthorityVersion is the only issuance contract redemption
// accepts. Bump it (and the derived-token prefix) when the bound authority
// identity changes so older tokens stop resolving.
const ResourceGrantAuthorityVersion = 1

// StoredResource is the stable application identity of one stored object. PhysicalPath
// is deliberately internal: API responses, persisted rich text and LLM prompts
// use resource://<handle> instead.
type StoredResource struct {
	ID               string         `json:"id" gorm:"type:varchar(36);primaryKey"`
	Handle           string         `json:"handle" gorm:"type:varchar(22);not null;uniqueIndex"`
	TenantID         uint64         `json:"tenant_id" gorm:"not null;index"`
	StorageBackendID string         `json:"storage_backend_id,omitempty" gorm:"type:varchar(36);index"`
	Provider         string         `json:"provider" gorm:"type:varchar(32);not null"`
	PhysicalPath     string         `json:"-" gorm:"type:text;not null"`
	LocationHash     string         `json:"-" gorm:"type:varchar(64);not null"`
	Kind             string         `json:"kind" gorm:"type:varchar(32);not null;default:'file'"`
	MimeType         string         `json:"mime_type,omitempty" gorm:"type:varchar(255);not null;default:''"`
	OriginalName     string         `json:"original_name,omitempty" gorm:"type:varchar(1024);not null;default:''"`
	Size             int64          `json:"size" gorm:"not null;default:0"`
	ContentHash      string         `json:"content_hash,omitempty" gorm:"type:varchar(64);not null;default:''"`
	Lifecycle        string         `json:"lifecycle" gorm:"type:varchar(16);not null;default:'persistent'"`
	ExpiresAt        *time.Time     `json:"expires_at,omitempty"`
	State            string         `json:"state" gorm:"type:varchar(16);not null;default:'active'"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	DeletedAt        gorm.DeletedAt `json:"deleted_at" gorm:"index"`
}

// TableName returns the resource registry table name.
func (StoredResource) TableName() string { return "resources" }

// BeforeCreate fills resource defaults before persistence.
func (r *StoredResource) BeforeCreate(_ *gorm.DB) error {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	if r.Kind == "" {
		r.Kind = "file"
	}
	if r.Lifecycle == "" {
		r.Lifecycle = ResourceLifecyclePersistent
	}
	if r.State == "" {
		r.State = ResourceStateActive
	}
	return nil
}

// MessageFileBindings contains authoritative file origins for an authorized message.
// MessageArtifact requires an explicit artifact binding to that exact message.
type MessageFileBindings struct {
	KnowledgeBaseIDs []string
	MessageArtifact  bool
}

// ResourceBinding connects a resource to a domain object that owns or uses it.
type ResourceBinding struct {
	ID         string    `json:"id" gorm:"type:varchar(36);primaryKey"`
	ResourceID string    `json:"resource_id" gorm:"type:varchar(36);not null;index"`
	TenantID   uint64    `json:"tenant_id" gorm:"not null;index"`
	OwnerType  string    `json:"owner_type" gorm:"type:varchar(32);not null"`
	OwnerID    string    `json:"owner_id" gorm:"type:varchar(64);not null"`
	Relation   string    `json:"relation" gorm:"type:varchar(32);not null;default:'attachment'"`
	CreatedAt  time.Time `json:"created_at"`
}

// TableName returns the resource binding table name.
func (ResourceBinding) TableName() string { return "resource_bindings" }

// BeforeCreate assigns an ID before persistence.
func (b *ResourceBinding) BeforeCreate(_ *gorm.DB) error {
	if b.ID == "" {
		b.ID = uuid.NewString()
	}
	return nil
}

// ResourceAccessGrant is a revocable, expiring read capability.
//
// The token is transport only: authority lives in the persisted issuer columns
// below, which are written exclusively by the server at issuance and rechecked
// against live policies on every redemption. AuthorityVersion 0 marks a row
// created before this authority existed (or by an older binary during a
// mixed-version rollout) and must be denied — it proves nothing.
type ResourceAccessGrant struct {
	ID        string `json:"id" gorm:"type:varchar(36);primaryKey"`
	TokenHash string `json:"-" gorm:"type:varchar(64);not null;uniqueIndex"`
	// ResourceID is the exact stored object the capability was issued for.
	ResourceID string `json:"resource_id" gorm:"type:varchar(36);not null;index"`
	// AccessScope is the operation vocabulary value; always read for file reads.
	AccessScope string     `json:"access_scope" gorm:"type:varchar(16);not null;default:'read'"`
	ExpiresAt   time.Time  `json:"expires_at" gorm:"not null;index"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`

	// AuthorityVersion is the issuance contract. Only the current version is
	// redeemable; any other value is denied without interpreting the rest.
	AuthorityVersion int `json:"authority_version" gorm:"not null;default:0"`
	// Issuer identities. Type/ID are the principal; UserID is the caller's
	// account (empty for machine principals). CredentialKeyID pins the Personal
	// MCP key used at issuance, rechecked live by id at redemption.
	IssuerPrincipalType string `json:"issuer_principal_type" gorm:"type:varchar(32);not null;default:''"`
	IssuerPrincipalID   string `json:"issuer_principal_id" gorm:"type:varchar(255);not null;default:''"`
	IssuerUserID        string `json:"issuer_user_id" gorm:"type:varchar(512);not null;default:''"`
	IssuerTenantID      uint64 `json:"issuer_tenant_id" gorm:"not null;default:0"`
	CredentialKeyID     uint64 `json:"credential_key_id" gorm:"not null;default:0"`
	// OwnerType/OwnerID pin the exact binding the grant was issued through
	// (knowledge, message, temporary_document). Redemption requires that
	// binding to still exist; revocation narrows to it.
	OwnerType string `json:"owner_type" gorm:"type:varchar(32);not null;default:''"`
	OwnerID   string `json:"owner_id" gorm:"type:varchar(64);not null;default:''"`
	// Document evidence: the knowledge/KB the bytes were claimed by and the
	// content version observed at issuance. Redemption denies on drift.
	KnowledgeBaseID string `json:"knowledge_base_id" gorm:"type:varchar(36);not null;default:''"`
	KnowledgeID     string `json:"knowledge_id" gorm:"type:varchar(36);not null;default:''"`
	DocumentVersion int64  `json:"document_version" gorm:"not null;default:0"`
	ContentHash     string `json:"content_hash" gorm:"type:varchar(64);not null;default:''"`
	// Operation is the exact capability; a body-read grant never authorizes a
	// download or any mutation.
	Operation string `json:"operation" gorm:"type:varchar(32);not null;default:''"`
}

// TableName returns the resource access grant table name.
func (ResourceAccessGrant) TableName() string { return "resource_access_grants" }

// BeforeCreate assigns an ID before persistence.
func (g *ResourceAccessGrant) BeforeCreate(_ *gorm.DB) error {
	if g.ID == "" {
		g.ID = uuid.NewString()
	}
	return nil
}

// BuildResourcePath creates a stable application resource reference.
func BuildResourcePath(handle string) string {
	return ResourceScheme + strings.TrimSpace(handle)
}

// ParseResourcePath validates and extracts a canonical resource handle.
func ParseResourcePath(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, ResourceScheme) {
		return "", false
	}
	handle := strings.TrimPrefix(value, ResourceScheme)
	if len(handle) != ResourceHandleLength {
		return "", false
	}
	for i := 0; i < len(handle); i++ {
		if !isResourceHandleChar(handle[i]) {
			return "", false
		}
	}
	return handle, true
}

func isResourceHandleChar(char byte) bool {
	return (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
		(char >= '0' && char <= '9') || char == '_' || char == '-'
}

var resourceReferenceRE = regexp.MustCompile(
	ResourceScheme + `[A-Za-z0-9_-]{` + strconv.Itoa(ResourceHandleLength) + `}`,
)

// ScanResourceReferences returns every distinct resource:// reference embedded
// in text, in order of first appearance.
//
// Rich text (a chat answer, a manual knowledge document) is the only place a
// reference's owner can be discovered after the fact: the body is what gets
// copied between a message and a knowledge entry, so re-binding on copy starts
// by reading the handles back out of it.
func ScanResourceReferences(text string) []string {
	if !strings.Contains(text, ResourceScheme) {
		return nil
	}
	seen := make(map[string]struct{})
	var refs []string
	for _, span := range resourceReferenceRE.FindAllStringIndex(text, -1) {
		// A longer run of handle characters is not a 22-char handle with
		// trailing text — it is a different (invalid) token, and binding the
		// truncated prefix would attach the wrong file.
		if span[1] < len(text) && isResourceHandleChar(text[span[1]]) {
			continue
		}
		ref := text[span[0]:span[1]]
		if _, exists := seen[ref]; exists {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	return refs
}
