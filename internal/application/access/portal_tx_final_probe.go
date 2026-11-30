//go:build portal_tx_final_probe

package access

import (
	"database/sql"
	"errors"
	"reflect"

	"github.com/Tencent/WeKnora/internal/types"
)

// ErrTxFinalUnsupported is an operator-probe configuration failure, never a grant.
var ErrTxFinalUnsupported = errors.New("portal_tx_final_unsupported")

// PortalTxFinalProbeRootPool accepts only the known root pool implementation.
// Unknown wrappers can hide an old transaction and are never guessed safe.
func PortalTxFinalProbeRootPool(pool any) bool {
	db, ok := pool.(*sql.DB)
	return ok && db != nil
}

// PortalTxFinalProbeTransaction deliberately rejects unknown/statement wrappers.
func PortalTxFinalProbeTransaction(pool any) bool {
	tx, ok := pool.(*sql.Tx)
	return ok && tx != nil
}

// RebindPortalFinalProbe preserves admitted evidence while replacing every
// authority reader. It neither authorizes nor refreshes the admission snapshot.
// Only the test-tagged transaction-owned composition may call this helper.
func RebindPortalFinalProbe(
	original *PortalKBTarget, expectedOriginal, resolver *PortalMCPResolver,
) (*PortalKBTarget, error) {
	if original == nil || expectedOriginal == nil || original.resolver != expectedOriginal || resolver == nil ||
		!resolver.Enabled || resolver.Store == nil || resolver.Public == nil ||
		resolver.Documents == nil || resolver.Documents.base == nil || resolver.Employees == nil ||
		original.resolver.Documents == nil || original.resolver.Public == nil ||
		original.resolver.Enabled != resolver.Enabled ||
		original.resolver.PublishedDefaults != resolver.PublishedDefaults {
		return nil, ErrTxFinalUnsupported
	}
	oldBase, ok := original.resolver.Documents.base.(*LiveDocumentBaseVerifier)
	if !ok || oldBase == nil || oldBase.Files != nil || original.resolver.Public == nil ||
		original.resolver.Public.options != resolver.Public.options ||
		!original.resolver.Documents.enabled || !resolver.Documents.enabled {
		return nil, ErrTxFinalUnsupported
	}
	copy := *original
	copy.resolver = resolver
	copy.credential = cloneTxFinalCredential(original.credential)
	copy.privateSnapshot = clonePortalSnapshot(original.privateSnapshot)
	copy.privateDocuments = append(original.privateDocuments[:0:0], original.privateDocuments...)
	copy.descriptor.IndexingStrategy = clonePortalSnapshotPointer(original.descriptor.IndexingStrategy)
	if original.public != nil {
		grant := *original.public
		grant.snapshot = clonePortalSnapshot(original.public.snapshot)
		grant.documents = append(original.public.documents[:0:0], original.public.documents...)
		copy.public = &grant
	}
	cloneGrants := func(grants []*DocumentReadGrant) ([]*DocumentReadGrant, error) {
		result := make([]*DocumentReadGrant, len(grants))
		for i, grant := range grants {
			if grant == nil || grant.reader != original.resolver.Documents {
				return nil, ErrTxFinalUnsupported
			}
			owned := *grant
			owned.reader = resolver.Documents
			owned.snapshot = clonePortalSnapshot(grant.snapshot)
			owned.subject = clonePortalSnapshotPointer(grant.subject)
			owned.credentialContext = cloneTxFinalCredential(grant.credentialContext)
			result[i] = &owned
		}
		return result, nil
	}
	var err error
	if copy.reads, err = cloneGrants(original.reads); err != nil {
		return nil, err
	}
	if copy.searches, err = cloneGrants(original.searches); err != nil {
		return nil, err
	}
	// This is the exact production comparator, including its sole epoch exception.
	if !samePortalSnapshot(copy.privateSnapshot, original.privateSnapshot) ||
		!reflect.DeepEqual(copy.DocumentIDs(), original.DocumentIDs()) {
		return nil, ErrTxFinalUnsupported
	}
	return &copy, nil
}

func cloneTxFinalCredential(original *types.TenantAPIKeyScope) *types.TenantAPIKeyScope {
	if original == nil {
		return nil
	}
	copy := *original
	copy.Capabilities = append(original.Capabilities[:0:0], original.Capabilities...)
	copy.KnowledgeBaseIDs = append(original.KnowledgeBaseIDs[:0:0], original.KnowledgeBaseIDs...)
	return &copy
}
