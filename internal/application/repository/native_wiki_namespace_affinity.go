package repository

import (
	"database/sql"

	"github.com/Tencent/WeKnora/internal/application/access"
	"gorm.io/gorm"
)

// VerifyNativeWikiNamespaceStoreDB is the required exact-receiver dispatcher
// for this PURE affinity protocol. Optional methods alone do not identify the
// outer receiver: Go promotes an embedded receiver's method into wrappers.
// Never replace this switch with a method-interface assertion. No SQL, grant,
// scoped dependency, context binding or DB getter is provided by this check.
func VerifyNativeWikiNamespaceStoreDB(store any, originalRoot *gorm.DB) error {
	switch native := store.(type) {
	case *userRepository:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *tenantMemberRepository:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *tenantRepository:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	case *knowledgeBaseRepository:
		return native.VerifyNativeWikiNamespaceStoreDB(originalRoot)
	default:
		return access.ErrForbidden
	}
}

func (r *userRepository) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if r == nil {
		return access.ErrForbidden
	}
	// GetUserByID reads r.db only. This says nothing about authentication,
	// session/token operations, account eligibility or any user permission.
	return nativeWikiNamespaceRootAffinity(r.db, originalRoot)
}

func (r *tenantMemberRepository) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if r == nil {
		return access.ErrForbidden
	}
	// Get and ListByUser read r.db only, with their existing predicates/order.
	return nativeWikiNamespaceRootAffinity(r.db, originalRoot)
}

func (r *tenantRepository) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if r == nil {
		return access.ErrForbidden
	}
	// GetTenantsByIDs reads r.db only; no rows or tenancy grant are returned.
	return nativeWikiNamespaceRootAffinity(r.db, originalRoot)
}

func (r *knowledgeBaseRepository) VerifyNativeWikiNamespaceStoreDB(originalRoot *gorm.DB) error {
	if r == nil {
		return access.ErrForbidden
	}
	// GetKnowledgeBaseByID/contentClockQuery read r.db. contentClocks,
	// contentDocuments and contentEntries affect SQL shape, not its root pool;
	// this pure check neither probes schemas nor copies/changes those flags.
	return nativeWikiNamespaceRootAffinity(r.db, originalRoot)
}

func nativeWikiNamespaceRootAffinity(owned, originalRoot *gorm.DB) error {
	for _, current := range []*gorm.DB{owned, originalRoot} {
		if current == nil || current.Config == nil || current.Statement == nil || current.Statement.Context == nil {
			return access.ErrForbidden
		}
		if err := current.Statement.Context.Err(); err != nil {
			return err
		}
		if current.Error != nil {
			return current.Error
		}
		// A native root is an actual *sql.DB, not a transaction, prepared or
		// promoted pool wrapper, nor an asserted matching name/DSN. Inspecting
		// identity must not try DB(), Ping or any other driver operation.
		pool, native := current.Statement.ConnPool.(*sql.DB)
		configured, configuredNative := current.Config.ConnPool.(*sql.DB)
		if !native || !configuredNative || pool == nil || configured == nil || pool != configured {
			return access.ErrForbidden
		}
	}
	if owned.Statement.ConnPool != originalRoot.Statement.ConnPool {
		return access.ErrForbidden
	}
	return nil
}
