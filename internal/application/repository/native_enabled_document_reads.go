package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

type nativeEnabledDocumentIdentityRead struct {
	original *knowledgeRepository
	frame    *gorm.DB
}

func NewNativeEnabledDocumentIdentityRead(original any, frame *gorm.DB) (types.NativeEnabledDocumentIdentityRead, error) {
	r, ok := original.(*knowledgeRepository)
	if !ok || r == nil {
		return nil, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	if err := access.CheckNativeEnabledRepositoryFactory(frame, r.db); err != nil {
		return nil, err
	}
	return &nativeEnabledDocumentIdentityRead{original: r, frame: frame}, nil
}

// Only numeric scalars cross the first consumer. CASE keeps class checks
// ahead of direct-column octet_length; no CAST or model hydration occurs.
const nativeEnabledDocumentIdentityHeader = `SELECT count(*),
coalesce(max(CASE WHEN typeof(tenant_id)='integer' AND tenant_id>0 THEN tenant_id ELSE 0 END),0),
coalesce(max(CASE WHEN typeof(knowledge_base_id)='text' THEN octet_length(knowledge_base_id) ELSE 0 END),0),
coalesce(sum(CASE WHEN typeof(tenant_id)='integer' AND tenant_id>0 AND typeof(knowledge_base_id)='text' THEN 0 ELSE 1 END),0)
FROM knowledges WHERE id=? AND deleted_at IS NULL`

const nativeEnabledDocumentIdentityMaterial = `SELECT tenant_id,knowledge_base_id
FROM knowledges WHERE id=? AND deleted_at IS NULL AND tenant_id=?
AND CASE WHEN typeof(knowledge_base_id)='text' THEN octet_length(knowledge_base_id) ELSE -1 END=?
AND (SELECT count(*) FROM knowledges WHERE id=? AND deleted_at IS NULL)=?`

func (r *nativeEnabledDocumentIdentityRead) ReadNativeEnabledDocumentIdentity(ctx context.Context, id string) (result types.NativeEnabledDocumentIdentity, err error) {
	if r == nil || r.original == nil || r.frame == nil {
		return result, access.ErrNativeWikiNamespaceUnsupportedProfile
	}
	call, err := access.BeginNativeEnabledDocumentIdentity(r.frame, ctx, r, id)
	if err != nil {
		return result, err
	}
	defer func() {
		if value := recover(); value != nil {
			err = errors.Join(err, access.CompleteNativeWikiNamespaceNFacadeRead(call, access.ErrNativeWikiNamespacePanic))
			result = types.NativeEnabledDocumentIdentity{}
			panic(value)
		}
		err = errors.Join(err, access.CompleteNativeWikiNamespaceNFacadeRead(call, err))
		if err != nil {
			result = types.NativeEnabledDocumentIdentity{}
		}
	}()
	read := call.ReadContext()
	var count, tenant, bytes, invalid uint64
	for fence := 0; fence < 2; fence++ {
		rows, queryErr := r.frame.WithContext(read).Raw(nativeEnabledDocumentIdentityHeader, id).Rows()
		if queryErr == nil {
			if !rows.Next() {
				queryErr = errors.Join(rows.Err(), access.ErrNativeWikiNamespaceUnsupportedTerminal)
			} else {
				queryErr = rows.Scan(&count, &tenant, &bytes, &invalid)
				if queryErr == nil && rows.Next() {
					queryErr = access.ErrNativeWikiNamespaceUnsupportedTerminal
				}
			}
			queryErr = errors.Join(queryErr, rows.Close(), rows.Err())
		}
		if err = access.NativeEnabledDocumentIdentityHeaderDone(r.frame, read, count, tenant, bytes, invalid, queryErr); err != nil {
			return result, err
		}
		if count != 0 || fence == 1 {
			break
		}
	}
	rows, queryErr := r.frame.WithContext(read).Raw(nativeEnabledDocumentIdentityMaterial, id, tenant, bytes, id, count).Rows()
	if queryErr == nil {
		if rows.Next() {
			result.Count = 1
			queryErr = rows.Scan(&result.Tenant, &result.KB)
			if queryErr == nil && rows.Next() {
				queryErr = access.ErrNativeWikiNamespaceUnsupportedTerminal
			}
		}
		queryErr = errors.Join(queryErr, rows.Close(), rows.Err())
	}
	err = access.NativeEnabledDocumentIdentityMaterialDone(r.frame, read, result, queryErr)
	return result, err
}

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
