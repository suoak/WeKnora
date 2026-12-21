package repository_test

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiNativeChannelObservationGenuineSourceAndBinding(t *testing.T) {
	for _, mode := range []string{
		"current",
		"config",
		"status",
		"config_blob",
		"oversize",
		"cumulative",
		"growth",
		"dependency",
		"cancel",
		"cancel_before",
		"cancel_dependency",
		"foreign_owner",
		"expired",
		"unsupported_personal",
		"unsupported_connector",
	} {
		t.Run(mode, func(t *testing.T) {
			_, repo, page, _ := assetWikiRevokedBrowserFixtureParent(t, false, false)
			ctx := repository.WithWikiInteractiveRead(documentaccess.Web("A", 1))
			err := repository.WithWikiInteractiveSnapshot(ctx, repo,
				func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
					return repository.CheckSelectedWikiChannelObservationForTest(tx.WithContext(scoped), page, mode)
				})
			switch mode {
			case "current":
				require.NoError(t, err)
			case "config", "status", "config_blob", "growth":
				require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
			case "dependency":
				require.ErrorIs(t, err, repository.WikiNativeChannelDependencyForTest)
			case "cancel", "cancel_before":
				require.ErrorIs(t, err, context.Canceled)
			case "cancel_dependency":
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, repository.WikiNativeChannelDependencyForTest)
			case "oversize", "cumulative":
				var budget *types.WikiMetadataReadBudgetError
				require.ErrorAs(t, err, &budget)
			default:
				require.ErrorIs(t, err, types.ErrAssetNotVisible)
			}
		})
	}
}
