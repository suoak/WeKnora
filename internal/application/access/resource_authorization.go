package access

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/types"
)

// MaxResourceAuthorizationBatch bounds explicit operations, not whole-library queries.
const MaxResourceAuthorizationBatch = 200

// ErrResourceAuthorizationChanged rejects stale authority rather than refreshing it silently.
var ErrResourceAuthorizationChanged = errors.New("resource authorization changed")

// ResourceRef pins the persisted ownership boundary. OrganizationID may be empty
// for a workspace not enrolled in an organization; it is never inferred from a SID.
type ResourceRef struct {
	OrganizationID string
	TenantID       uint64
	KBID           string
	KnowledgeID    string
	Destination    ResourceDestination
}

// ResourceDestination binds transfer authority to a persisted destination.
// A source-only grant cannot authorize moving or copying into another audience.
type ResourceDestination struct {
	OrganizationID string
	TenantID       uint64
	KBID           string
}

// ResourceAccessVersions is a complete authorization dependency vector.
type ResourceAccessVersions struct {
	Identity, Credential, Membership, ACL, Source, Lifecycle, Protection int64
	Content                                                              string
	Destination                                                          string
}

// ResourceAccessFacts contains operation-specific server decisions. A fact loader
// reuses existing identity/KB/ACL/source policies; request bodies cannot supply it.
type ResourceAccessFacts struct {
	ResourceRef
	Versions            ResourceAccessVersions
	ACLMode             string
	BoundaryAllowed     bool
	BaseAllowed         bool
	DocumentAllowed     bool
	ExplicitDeny        bool
	IndependentAllowed  bool
	SourceAllowed       bool
	ProtectionAllowed   bool
	DestinationAllowed  bool
	AudiencePreserved   bool
	ProtectionPreserved bool
	Lifecycle           assetlifecycle.State
	RetrievalEnabled    bool
	ValidUntil          time.Time
}

// ResourceAccessBatch binds one fresh fact read to the real principal/credential.
type ResourceAccessBatch struct {
	Caller    types.Caller
	Principal types.Principal
	Facts     []ResourceAccessFacts
}

// ResourceAccessLoader batch-loads current effective facts, never old Context
// grants or user-editable Metadata. Missing rows/errors cannot mean inheritance.
// Implementations must check credential/identity liveness and source permissions.
type ResourceAccessLoader interface {
	LoadResourceAccessBatch(context.Context, types.ResourceOperation, []ResourceRef) (*ResourceAccessBatch, error)
}

// GrantAuthority is the server-produced issuance evidence for one capability.
// It is never decoded from a request body: the adapter derives it from the
// authenticated caller and the live policies that let that caller read the
// bytes. The catalog copies it onto the row, and redemption replays every part
// of it against current state.
type GrantAuthority struct {
	PrincipalType   string
	PrincipalID     string
	UserID          string
	TenantID        uint64
	CredentialKeyID uint64
	// OwnerType/OwnerID pin the exact binding the reference was read through.
	OwnerType string
	OwnerID   string
	// KnowledgeBaseID/KnowledgeID/DocumentVersion/ContentHash pin the document
	// whose policy authorized the read and the content version observed then.
	KnowledgeBaseID string
	KnowledgeID     string
	DocumentVersion int64
	ContentHash     string
	Operation       types.ResourceOperation
}

// GrantAuthorityIssuer derives the issuance evidence for a stored resource.
// Returning an error denies issuance; the caller must not fall back to a
// looser authority.
type GrantAuthorityIssuer interface {
	IssueGrantAuthority(ctx context.Context, resource *types.StoredResource) (GrantAuthority, error)
}

// IssuedGrantRevalidator re-derives the current facts for a persisted
// capability from its recorded issuer. It is the redemption half of issuance:
// the row supplies who was authorized, and the adapter re-runs every live
// identity, membership, share, credential, source and document check.
type IssuedGrantRevalidator interface {
	RevalidateIssuedGrant(ctx context.Context, grant *types.ResourceAccessGrant) error
}

// TaskKBGrant returns the single server-issued worker scope carried by ctx.
// It exists only because WithKBTaskWrite created it inside an already admitted
// operation; a request cannot produce it. Callers use it to attribute narrow
// system-task provenance instead of inventing a human identity.
func TaskKBGrant(ctx context.Context) (kbID string, tenantID uint64, ok bool) {
	grants, _ := ctx.Value(types.KBGrantsContextKey).([]kbGrant)
	for _, grant := range grants {
		if grant.task && grant.kbID != "" && grant.tenantID != 0 {
			return grant.kbID, grant.tenantID, true
		}
	}
	return "", 0, false
}

// ResourceRefFromGrant returns the persisted authorization boundary. It is
// only a lookup key; the revalidator supplies the current decision.
func ResourceRefFromGrant(grant *types.ResourceAccessGrant) ResourceRef {
	return ResourceRef{
		TenantID:    grant.IssuerTenantID,
		KBID:        grant.KnowledgeBaseID,
		KnowledgeID: grant.KnowledgeID,
	}
}

// ResourceAuthorizer composes existing policy decisions for all consumers.
// It owns no competing role, identity, ACL or resource database.
type ResourceAuthorizer struct{ loader ResourceAccessLoader }

// NewResourceAuthorizer requires a current server-side fact adapter.
func NewResourceAuthorizer(loader ResourceAccessLoader) *ResourceAuthorizer {
	return &ResourceAuthorizer{loader: loader}
}

// ResourceAuthorizationAudit is historical evidence, never a reusable grant.
// It deliberately omits names, titles, groups, source locators and document text.
type ResourceAuthorizationAudit struct {
	// CredentialKeyID and CredentialScopeType pin the server-authenticated
	// credential that authorized this operation. They are audit evidence only.
	CredentialKeyID     uint64 `json:"credential_key_id,omitempty"`
	CredentialScopeType string `json:"credential_scope_type,omitempty"`
	ResourceRef
	Operation types.ResourceOperation
	Actor     types.Principal
	Versions  ResourceAccessVersions
	Digest    string
}

// ResourceGrant is opaque and exact-operation scoped. It cannot mint KB membership.
type ResourceGrant struct {
	authorizer *ResourceAuthorizer
	operation  types.ResourceOperation
	refs       []ResourceRef
	digest     string
	audit      []ResourceAuthorizationAudit
}

// AuthorizeBatch admits all resources or none; it discloses no denied resource metadata.
func (a *ResourceAuthorizer) AuthorizeBatch(
	ctx context.Context, op types.ResourceOperation, refs []ResourceRef,
) (*ResourceGrant, error) {
	if a == nil || a.loader == nil || !op.Valid() || op == types.ResourcePurge ||
		len(refs) == 0 || len(refs) > MaxResourceAuthorizationBatch {
		return nil, ErrForbidden
	}
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	key, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	userGlobalRead := keyed && key.KeyID != 0 && key.ScopeType == types.APIKeyScopeUserMCP &&
		principal.Type == types.PrincipalWebUser && (op == types.ResourceRead || op == types.ResourceRetrieve)
	if !ok || !principal.Valid() || (caller.TenantID == 0 && !userGlobalRead) ||
		(principal.Type == types.PrincipalWebUser && principal.ID != caller.UserID) {
		return nil, ErrUnauthorized
	}
	selected := append([]ResourceRef(nil), refs...)
	sort.Slice(selected, func(i, j int) bool { return selected[i].KnowledgeID < selected[j].KnowledgeID })
	for i, ref := range selected {
		if ref.TenantID == 0 || ref.KBID == "" || ref.KnowledgeID == "" ||
			(i > 0 && selected[i-1].KnowledgeID == ref.KnowledgeID) {
			return nil, ErrForbidden
		}
		if op == types.ResourceMove || op == types.ResourceCopy {
			if ref.Destination.TenantID == 0 || ref.Destination.KBID == "" {
				return nil, ErrForbidden
			}
		} else if ref.Destination != (ResourceDestination{}) {
			// P0 restore is restricted to the original location.
			return nil, ErrForbidden
		}
	}
	// Give the adapter its own slice; it cannot change the requested target set.
	batch, err := a.loader.LoadResourceAccessBatch(ctx, op, append([]ResourceRef(nil), selected...))
	if err != nil {
		return nil, err
	}
	if batch == nil || batch.Caller != caller || batch.Principal != principal || len(batch.Facts) != len(selected) {
		return nil, ErrForbidden
	}
	facts := append([]ResourceAccessFacts(nil), batch.Facts...)
	sort.Slice(facts, func(i, j int) bool { return facts[i].KnowledgeID < facts[j].KnowledgeID })
	now := time.Now().UTC()
	for i, fact := range facts {
		if fact.ResourceRef != selected[i] || !resourceOperationAllowed(op, fact, now) {
			return nil, ErrForbidden
		}
		// Expiry limits freshness; extending a fresh read's short lease does not
		// change its identity/content/policy evidence on every revalidation.
		facts[i].ValidUntil = time.Time{}
	}
	encoded, err := json.Marshal(struct {
		Caller    types.Caller
		Principal types.Principal
		Operation types.ResourceOperation
		Keyed     bool
		Key       types.TenantAPIKeyScope
		Facts     []ResourceAccessFacts
	}{caller, principal, op, keyed, key.Normalize(), facts})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(encoded)
	digest := hex.EncodeToString(sum[:])
	grant := &ResourceGrant{authorizer: a, operation: op, refs: selected, digest: digest}
	credentialKeyID := uint64(0)
	credentialScopeType := ""
	if keyed {
		normalized := key.Normalize()
		if normalized.ScopeType == types.APIKeyScopeUserMCP && normalized.KeyID != 0 {
			credentialKeyID = normalized.KeyID
			credentialScopeType = string(normalized.ScopeType)
		}
	}
	for _, fact := range facts {
		grant.audit = append(grant.audit, ResourceAuthorizationAudit{
			ResourceRef: fact.ResourceRef, Operation: op, Actor: principal, Versions: fact.Versions, Digest: digest,
			CredentialKeyID: credentialKeyID, CredentialScopeType: credentialScopeType,
		})
	}
	return grant, nil
}

func resourceOperationAllowed(op types.ResourceOperation, f ResourceAccessFacts, now time.Time) bool {
	return ResourceOperationAllowed(op, f, now)
}

// ResourceOperationAllowed exposes the exact per-fact decision so persisted
// capability revalidation composes the same policy instead of a parallel one.
func ResourceOperationAllowed(op types.ResourceOperation, f ResourceAccessFacts, now time.Time) bool {
	if !f.BoundaryAllowed || !f.SourceAllowed || !f.ProtectionAllowed || f.ExplicitDeny ||
		f.ValidUntil.IsZero() || !now.Before(f.ValidUntil) || f.Versions.Content == "" {
		return false
	}
	for _, v := range []int64{
		f.Versions.Identity, f.Versions.Credential, f.Versions.Membership,
		f.Versions.ACL, f.Versions.Source, f.Versions.Lifecycle, f.Versions.Protection,
	} {
		if v < 0 {
			return false
		}
	}
	switch f.ACLMode {
	case "inherit":
		if !f.BaseAllowed {
			return false
		}
	case "restrict":
		if !f.BaseAllowed || !f.DocumentAllowed {
			return false
		}
	case "independent":
		if !f.IndependentAllowed || !f.DocumentAllowed {
			return false
		}
	default:
		return false
	}
	switch op {
	case types.ResourceMove, types.ResourceCopy:
		return f.Lifecycle == assetlifecycle.Active && f.DestinationAllowed &&
			f.AudiencePreserved && f.ProtectionPreserved && f.Versions.Destination != ""
	case types.ResourceInspectAsset, types.ResourceManageACL, types.ResourceManageProtection:
		return f.Lifecycle == assetlifecycle.Active || f.Lifecycle == assetlifecycle.Trashed ||
			f.Lifecycle == assetlifecycle.Restoring || f.Lifecycle == assetlifecycle.Archived ||
			f.Lifecycle == assetlifecycle.Revoked
	case types.ResourceRestore:
		return f.Lifecycle == assetlifecycle.Trashed || f.Lifecycle == assetlifecycle.Restoring
	case types.ResourceRetrieve:
		return f.Lifecycle == assetlifecycle.Active && f.RetrievalEnabled
	default:
		return op != types.ResourcePurge && f.Lifecycle == assetlifecycle.Active
	}
}

// Require rechecks the same subject, operation and target set before consumption.
// It grants no extra operation even when that operation would also be allowed.
func (g *ResourceGrant) Require(ctx context.Context, op types.ResourceOperation, refs []ResourceRef) error {
	if g == nil || g.authorizer == nil || op != g.operation || len(refs) != len(g.refs) {
		return ErrForbidden
	}
	fresh, err := g.authorizer.AuthorizeBatch(ctx, op, refs)
	if err != nil {
		return err
	}
	if fresh.digest != g.digest {
		return ErrResourceAuthorizationChanged
	}
	return nil
}

// RequireResource consumes one member without widening a batch grant. The
// complete admitted set is revalidated, preserving its all-or-none semantics.
func (g *ResourceGrant) RequireResource(ctx context.Context, op types.ResourceOperation, ref ResourceRef) error {
	if g == nil || op != g.operation {
		return ErrForbidden
	}
	for _, selected := range g.refs {
		if selected == ref {
			return g.Require(ctx, op, g.refs)
		}
	}
	return ErrForbidden
}

// AuditSnapshot returns detached evidence; restoring it cannot restore authority.
func (g *ResourceGrant) AuditSnapshot() []ResourceAuthorizationAudit {
	if g == nil {
		return nil
	}
	return append([]ResourceAuthorizationAudit(nil), g.audit...)
}

// AllowedBatch evaluates a listing/action projection with one live fact load.
// Decisions are not grants: mutations and file reads still require AuthorizeBatch.
func (a *ResourceAuthorizer) AllowedBatch(ctx context.Context, op types.ResourceOperation,
	refs []ResourceRef,
) (map[string]bool, error) {
	if a == nil || a.loader == nil || !op.Valid() || op == types.ResourcePurge || len(refs) == 0 ||
		len(refs) > MaxResourceAuthorizationBatch {
		return nil, ErrForbidden
	}
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok || !principal.Valid() {
		return nil, ErrUnauthorized
	}
	batch, err := a.loader.LoadResourceAccessBatch(ctx, op, append([]ResourceRef(nil), refs...))
	if err != nil {
		return nil, err
	}
	if batch == nil || batch.Caller != types.CallerFromContext(ctx) || batch.Principal != principal ||
		len(batch.Facts) != len(refs) {
		return nil, ErrForbidden
	}
	wanted := make(map[string]ResourceRef, len(refs))
	for _, ref := range refs {
		if ref.KnowledgeID == "" || ref.KBID == "" || ref.TenantID == 0 || ref.Destination != (ResourceDestination{}) {
			return nil, ErrForbidden
		}
		if _, exists := wanted[ref.KnowledgeID]; exists {
			return nil, ErrForbidden
		}
		wanted[ref.KnowledgeID] = ref
	}
	allowed := make(map[string]bool, len(refs))
	for _, fact := range batch.Facts {
		ref, found := wanted[fact.KnowledgeID]
		if !found || ref != fact.ResourceRef {
			return nil, ErrForbidden
		}
		if _, duplicate := allowed[fact.KnowledgeID]; duplicate {
			return nil, ErrForbidden
		}
		allowed[fact.KnowledgeID] = resourceOperationAllowed(op, fact, time.Now().UTC())
	}
	return allowed, nil
}
