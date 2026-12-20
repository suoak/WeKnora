package types

import "testing"

func TestResourceOperationsPreserveReadOnlyAdapter(t *testing.T) {
	for _, op := range []ResourceOperation{
		ResourceRead, ResourceDownload, ResourceRetrieve, ResourceEdit, ResourceReparse,
		ResourceMove, ResourceCopy, ResourceShare, ResourceArchive, ResourceTrash, ResourceRestore,
		ResourceManageACL, ResourceManageProtection, ResourcePurge, ResourceInspectAsset,
	} {
		if !op.Valid() {
			t.Fatal(op)
		}
		legacy, adapted := op.DocumentReadOperation()
		read := op == ResourceRead || op == ResourceDownload || op == ResourceRetrieve
		if adapted != read || (adapted && !legacy.Valid()) {
			t.Fatal(op, legacy, adapted)
		}
	}
	if ResourceOperation("approved_purge").Valid() {
		t.Fatal("client cause is not an operation or authority")
	}
}
