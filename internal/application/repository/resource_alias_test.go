package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestRegisteredAliasLookupIncludesAllIdentitiesAndTombstones(t *testing.T) {
	db, repo := openResourceIntegrityTestDB(t, false)
	rows := []types.StoredResource{
		{
			Handle: "AbCdEfGhIjKlMnOpQrStUv", TenantID: 1, StorageBackendID: "a", Provider: "local",
			PhysicalPath: "storage://a/local://shared/file.pdf", LocationHash: "a",
		},
		{
			Handle: "BbCdEfGhIjKlMnOpQrStUv", TenantID: 2, StorageBackendID: "b", Provider: "local",
			PhysicalPath: "storage://b/local://shared/file.pdf", LocationHash: "b", State: types.ResourceStateDeleted,
		},
		{
			Handle: "CbCdEfGhIjKlMnOpQrStUv", TenantID: 3, StorageBackendID: "a", Provider: "local",
			PhysicalPath: "local://shared/file.pdf", LocationHash: "c",
		},
		{
			Handle: "DbCdEfGhIjKlMnOpQrStUv", TenantID: 4, StorageBackendID: "mismatched", Provider: "local",
			PhysicalPath: "storage://corrupt/local://shared/file.pdf", LocationHash: "d",
		},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}
	require.NoError(t, db.Delete(&rows[1]).Error)
	for _, locator := range []string{
		"local://shared/file.pdf", "storage://a/local://shared/file.pdf", "storage://wrong/local://shared/file.pdf",
	} {
		found, err := repo.FindRegisteredResourceAliases(context.Background(), locator)
		require.NoError(t, err)
		require.Len(t, found, 4, "selection and denial belong to the catalog, including wrong-backend candidates")
	}
	found, err := repo.FindRegisteredResourceAliases(context.Background(), "local://unrelated/file.pdf")
	require.NoError(t, err)
	require.Empty(t, found)
}
