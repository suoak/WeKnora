package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
)

// GetReparseResource never resolves a handle outside the persisted tenant.
func (r *resourceRepository) GetReparseResource(
	ctx context.Context,
	tenant uint64,
	handle string,
) (*types.StoredResource, error) {
	if r == nil || r.db == nil || tenant == 0 || handle == "" {
		return nil, errors.New("invalid reparse resource scope")
	}
	var row types.StoredResource
	err := r.db.WithContext(ctx).
		Select("handle", "tenant_id", "storage_backend_id", "provider", "physical_path", "state", "lifecycle",
			"expires_at").
		Where("tenant_id = ? AND handle = ? AND state = ?", tenant, handle, types.ResourceStateActive).
		Take(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetReparseBackend reads only active local bindings. Decode the prefix without
// invoking provider configuration or treating undecodable data as a global root.
func (r *storageBackendRepository) GetReparseBackend(
	ctx context.Context,
	tenant uint64,
	id string,
) (*types.StorageBackend, error) {
	if r == nil || r.db == nil || tenant == 0 || id == "" {
		return nil, errors.New("invalid reparse backend scope")
	}
	var row struct {
		ID        string
		TenantID  uint64
		Provider  string
		Status    string
		RawConfig []byte
	}
	err := r.db.WithContext(ctx).Model(&types.StorageBackend{}).
		Select("id, tenant_id, provider, status, config AS raw_config").
		Where("tenant_id = ? AND id = ? AND provider = ? AND status = ?", tenant, id, "local",
			types.StorageBackendStatusActive).
		Take(&row).Error
	if err != nil {
		return nil, err
	}
	var config *struct {
		Prefix json.RawMessage `json:"path_prefix"`
	}
	if json.Unmarshal(row.RawConfig, &config) != nil || config == nil {
		return nil, errors.New("invalid reparse backend configuration")
	}
	var prefix string
	if raw := config.Prefix; raw != nil {
		if string(raw) == "null" || json.Unmarshal(raw, &prefix) != nil {
			return nil, errors.New("invalid reparse backend prefix")
		}
	}
	return &types.StorageBackend{
		ID: row.ID, TenantID: row.TenantID, Provider: row.Provider, Status: row.Status,
		Config: types.StorageBackendConfig{PathPrefix: prefix},
	}, nil
}
