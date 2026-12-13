package types

// ResourceOperation names an exact permission, independently of a space role.
// Existing DocumentOperation wire values remain compatible through adapters.
type ResourceOperation string

// Resource operations do not imply one another or enable an endpoint by themselves.
const (
	ResourceRead             ResourceOperation = "read"
	ResourceDownload         ResourceOperation = "download"
	ResourceRetrieve         ResourceOperation = "retrieve"
	ResourceEdit             ResourceOperation = "edit"
	ResourceReparse          ResourceOperation = "reparse"
	ResourceMove             ResourceOperation = "move"
	ResourceCopy             ResourceOperation = "copy"
	ResourceShare            ResourceOperation = "share"
	ResourceArchive          ResourceOperation = "archive"
	ResourceTrash            ResourceOperation = "trash"
	ResourceRestore          ResourceOperation = "restore"
	ResourceManageACL        ResourceOperation = "manage_acl"
	ResourceManageProtection ResourceOperation = "manage_protection"
	ResourcePurge            ResourceOperation = "purge"
	ResourceInspectAsset     ResourceOperation = "inspect_asset"
)

// Valid checks the operation vocabulary, never the caller's authority.
func (o ResourceOperation) Valid() bool {
	switch o {
	case ResourceRead, ResourceDownload, ResourceRetrieve, ResourceEdit, ResourceReparse,
		ResourceMove, ResourceCopy, ResourceShare, ResourceArchive, ResourceTrash, ResourceRestore,
		ResourceManageACL, ResourceManageProtection, ResourcePurge, ResourceInspectAsset:
		return true
	}
	return false
}

// DocumentReadOperation adapts only read capabilities to the existing reader.
// In particular, trash and restore can never enter its read-only authorization.
func (o ResourceOperation) DocumentReadOperation() (DocumentOperation, bool) {
	switch o {
	case ResourceRead:
		return DocumentRead, true
	case ResourceDownload:
		return DocumentFile, true
	case ResourceRetrieve:
		return DocumentSearch, true
	}
	return "", false
}
