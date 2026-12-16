package repository_test

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiNativeSourceObservationReexecutesGenuineOriginalProof(t *testing.T) {
	for _, mode := range []string{"current", "content", "revoked", "wrong_row", "expired", "foreign_owner"} {
		t.Run(mode, func(t *testing.T) {
			// Existing real A+B seal -> lifecycle withdrawal -> parsed B
			// reconstruction -> normal seal/private receipt. No positive ledger,
			// seal or channel publication is synthesized for this observation.
			_, repo, page, _ := assetWikiRevokedBrowserFixtureParent(t, false, false)
			ctx := repository.WithWikiInteractiveRead(documentaccess.Web("A", 1))
			err := repository.WithWikiInteractiveSnapshot(ctx, repo,
				func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
					return repository.CheckSelectedWikiSourceObservationForTest(tx.WithContext(scoped), page, mode)
				})
			if mode == "current" {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "a cached matching observation must never substitute for current original source proof")
			}
		})
	}
}
