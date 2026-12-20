package interfaces

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

// ResourceCleaner owns process-lifetime cleanup callbacks (database clients,
// worker pools, etc.). It is unrelated to persisted StoredResource records.
type ResourceCleaner interface {
	Register(cleanup types.CleanupFunc)
	RegisterWithName(name string, cleanup types.CleanupFunc)
	// Promote moves callbacks registered under name so Cleanup runs them
	// first. Cleanup's order is reverse registration order.
	Promote(name string)
	Cleanup(ctx context.Context) []error
}

// ResourceRepository persists stable resource identities, ownership bindings,
// and short-lived access grants.
type ResourceRepository interface {
	Create(ctx context.Context, resource *types.StoredResource) error
	GetByID(ctx context.Context, id string) (*types.StoredResource, error)
	GetByHandle(ctx context.Context, handle string) (*types.StoredResource, error)
	GetByTenantLocation(ctx context.Context, tenantID uint64, locationHash string) (*types.StoredResource, error)
	MarkDeleted(ctx context.Context, id string) error
	CreateBinding(ctx context.Context, binding *types.ResourceBinding) error
	DeleteBinding(ctx context.Context, resourceID, ownerType, ownerID string) error
	CountBindings(ctx context.Context, resourceID string) (int64, error)
	IsReferencedByKnowledgeBase(
		ctx context.Context,
		tenantID uint64,
		kbID, resourceID string,
	) (bool, error)
	GetMessageFileBindings(
		ctx context.Context,
		tenantID uint64,
		resourceID, messageID string,
	) (*types.MessageFileBindings, error)
	CreateGrant(ctx context.Context, grant *types.ResourceAccessGrant) error
	GetValidGrant(ctx context.Context, tokenHash string, now time.Time) (*types.ResourceAccessGrant, error)
	DeleteExpiredGrants(ctx context.Context, before time.Time) error
}

// ResourceRegistration describes one physical object at registration time.
type ResourceRegistration struct {
	Kind         string
	MimeType     string
	OriginalName string
	Size         int64
	ContentHash  string
	Temporary    bool
}

// ResourceCatalog maps public resource references to internal storage
// locations and manages their access capabilities.
type ResourceCatalog interface {
	Register(ctx context.Context, tenantID uint64, physicalPath string, meta ResourceRegistration) (string, error)
	Resolve(ctx context.Context, reference string) (*types.StoredResource, error)
	ResolvePath(ctx context.Context, value string) (string, *types.StoredResource, error)
	Bind(ctx context.Context, reference, ownerType, ownerID, relation string) error
	// Release drops one owner's claim on a resource and reports how many
	// claims remain. Callers use the count to decide whether the bytes may be
	// deleted: a resource still referenced by another owner — the assistant
	// message an answer was saved from, a second knowledge entry — must
	// survive the owner being removed.
	//
	// remaining is -1 when the answer is unknown (the reference is not a
	// catalog handle, or the count could not be read), which callers should
	// treat as "delete as before" rather than as "keep forever".
	Release(ctx context.Context, reference, ownerType, ownerID string) (remaining int64, err error)
	MarkDeleted(ctx context.Context, reference string) error
	CreateAccessGrant(ctx context.Context, reference string, ttl time.Duration) (string, error)
	ResolveAccessGrant(ctx context.Context, token string) (*types.StoredResource, error)
}

// RegisteredResourceAliasRepository includes tombstones and all tenant/backend
// candidates. Callers must reject ambiguity before applying current policy.
type RegisteredResourceAliasRepository interface {
	FindRegisteredResourceAliases(context.Context, string) ([]types.StoredResource, error)
}

// RegisteredResourceAliasCatalog is a file-boundary extension. ResolvePath
// remains an internal IO mapping, without introducing grant policy there.
type RegisteredResourceAliasCatalog interface {
	ResolveRegisteredResourceAlias(context.Context, string) (*types.StoredResource, error)
}

// KBResourceLookup verifies an explicit binding to a live knowledge document.
// Text references and common storage tenancy never establish ownership.
type KBResourceLookup interface {
	IsReferencedByKnowledgeBase(ctx context.Context, tenantID uint64, kbID, reference string) (bool, error)
}

// MessageFileBindingLookup resolves explicit KB and message-artifact bindings.
// Only the catalog can turn a raw locator into a registered resource identity.
type MessageFileBindingLookup interface {
	GetMessageFileBindings(
		ctx context.Context,
		tenantID uint64,
		reference, messageID string,
	) (*types.MessageFileBindings, error)
}

// LegacyResourceHashInit describes a CAS-guarded one-time content_hash and
// size initialization for an active historical resource whose hash is empty.
type LegacyResourceHashInit struct {
	Expected    *types.StoredResource
	OwnerType   string
	OwnerID     string
	ContentHash string
	Size        int64
}

// ResourceIntegrityRepository is a narrow optional extension implemented by
// the persistent ResourceRepository to initialize missing legacy hashes without
// mutating populated, deleted, expired, or knowledge-retained resources.
type ResourceIntegrityRepository interface {
	InitializeLegacyContentHash(ctx context.Context, init LegacyResourceHashInit) (bool, error)
}

// ResourceContentHasher computes the actual SHA-256 hex digest and byte size
// from a resource's exact stored storage backend and physical path.
type ResourceContentHasher func(
	ctx context.Context,
	resource *types.StoredResource,
) (contentHash string, size int64, err error)

// LegacyResourceGrantCatalog is a narrow optional extension on ResourceCatalog
// allowing trusted file-layer callers to supply an exact-backend hasher before
// ordinary grant issuance when a legacy Web resource has an empty content_hash.
type LegacyResourceGrantCatalog interface {
	CreateAccessGrantWithLegacyHashInit(
		ctx context.Context,
		reference string,
		ttl time.Duration,
		hashFn ResourceContentHasher,
	) (string, error)
}
