//go:build portal_tx_final_probe

package file

import (
	"errors"

	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// RebindLocalFinalProbe owns the SQL-bearing decorator and retains only a
// copied physical local-file configuration. No unknown driver/closure survives.
// Remote providers and dynamic storage resolvers are deliberately unsupported.
func RebindLocalFinalProbe(
	original interfaces.FileService, catalog interfaces.ResourceCatalog,
) (interfaces.FileService, error) {
	unsupported := errors.New("portal_tx_final_unsupported_file_adapter")
	if catalog == nil {
		return nil, unsupported
	}
	switch source := original.(type) {
	case *resourceCatalogFileService:
		if source == nil {
			return nil, unsupported
		}
		inner, err := RebindLocalFinalProbe(source.inner, catalog)
		if err != nil {
			return nil, err
		}
		return &resourceCatalogFileService{inner: inner, catalog: catalog, externalURL: source.externalURL}, nil
	case *backendScopedFileService:
		if source == nil {
			return nil, unsupported
		}
		inner, err := RebindLocalFinalProbe(source.inner, catalog)
		if err != nil {
			return nil, err
		}
		return &backendScopedFileService{backendID: source.backendID, inner: inner}, nil
	case *localFileService:
		if source == nil {
			return nil, unsupported
		}
		copy := *source
		return &copy, nil
	default:
		return nil, unsupported
	}
}
