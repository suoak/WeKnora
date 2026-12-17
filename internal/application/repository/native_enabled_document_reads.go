package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Exact native dispatch precedes any method call. This is pure affinity
// validation, not a transaction capability or arbitrary factory registration.
func CheckNativeEnabledRepositoryRoot(original any, root *gorm.DB) error {
	var db *gorm.DB
	switch r := original.(type) {
	case *knowledgeRepository:
		if r != nil {
			db = r.db
		}
	case *knowledgeBaseRepository:
		if r != nil {
			db = r.db
		}
	case *tenantAPIKeyRepository:
		if r != nil {
			db = r.db
		}
	case *chunkRepository:
		if r != nil {
			db = r.db
		}
	case *EnterpriseAccessRepository:
		if r != nil && r.versions != nil {
			db = r.db
		}
	case *KnowHubPersonalUserVerifier:
		if r != nil {
			db = r.DB
		}
	default:
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if db == nil {
		return access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return nativeA0RepositoryRoot(db, root)
}

// Fixed root forwarding only: no root/DB/pool getter leaves the repository.
// Access owns preflight, resource lifetime and the actual enabled operation.
func ReadNativeEnabledKnowledgeByID(ctx context.Context, original any, composition types.NativeEnabledDocumentComposition, id string) (*types.Knowledge, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	return access.ReadNativeEnabledKnowledgeByID(ctx, r.db, composition, id)
}
