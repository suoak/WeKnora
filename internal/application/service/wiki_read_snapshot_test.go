package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestWikiSharedSnapshotChecksActualPersonalStorePool(t *testing.T) {
	f, other := documentaccess.New(t), documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	base := &wikiPageService{repo: repository.NewWikiPageRepository(db)}
	ctx := repository.WithWikiInteractiveRead(documentaccess.Web("A", 1))
	for _, wrong := range []bool{false, true} {
		storeDB := db
		if wrong {
			storeDB = other.DB
		}
		reader := &agentSharedWikiReader{WikiPageService: base, service: base, store: &repository.PersonalWikiStore{DB: storeDB}}
		called := false
		err := reader.WithWikiInteractiveSnapshot(ctx, func(scoped context.Context, service interfaces.WikiPageService) error {
			called = true
			current, ok := service.(*agentSharedWikiReader)
			require.True(t, ok)
			store := current.store.(*repository.PersonalWikiStore)
			var value int
			require.NoError(t, store.DB.Raw("SELECT 1").Scan(&value).Error)
			require.Equal(t, 1, value)
			require.True(t, store.DB.Statement.Context == scoped)
			return current.WithWikiInteractiveSnapshot(scoped, func(nested context.Context, _ interfaces.WikiPageService) error {
				require.True(t, nested == scoped)
				return nil
			})
		})
		if wrong {
			require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
			require.False(t, called, "foreign store must be refused before callback")
		} else {
			require.NoError(t, err)
			require.True(t, called)
		}
	}
}
