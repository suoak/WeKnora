package repository

import (
	"context"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

var _ interfaces.RegisteredResourceAliasRepository = (*resourceRepository)(nil)

// FindRegisteredResourceAliases deliberately includes deleted rows and foreign
// tenants. Filtering them out would turn a protected locator into a raw bypass.
func (r *resourceRepository) FindRegisteredResourceAliases(
	ctx context.Context, value string,
) ([]types.StoredResource, error) {
	inner := value
	if _, path, scoped := types.ParseStorageBackendPath(value); scoped {
		inner = path
	}
	var rows []types.StoredResource
	// Match the physical wrapper independently of storage_backend_id so corrupt
	// or mismatched persisted backend metadata cannot hide a protected alias.
	pattern := "storage://%/" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(inner)
	err := r.db.WithContext(ctx).Unscoped().Where(
		"physical_path = ? OR physical_path = ? OR physical_path LIKE ? ESCAPE '!'",
		value, inner, pattern).Find(&rows).Error
	return rows, err
}
