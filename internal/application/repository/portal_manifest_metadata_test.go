package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func metadataSliceNext(rows []manifestMetadataCandidate) func() (manifestMetadataCandidate, bool, error) {
	i := 0
	return func() (manifestMetadataCandidate, bool, error) {
		if i == len(rows) {
			return manifestMetadataCandidate{}, false, nil
		}
		row := rows[i]
		i++
		return row, true, nil
	}
}

func TestPortalManifestMetadataListLiteralAndGoUnicodeSemantics(t *testing.T) {
	rows := []manifestMetadataCandidate{
		{id: "a", title: "İSTANBUL %_!"},
		{id: "b", title: "other", file: "İSTANBUL %_!"},
		{id: "c", title: "istanbul %_!"},
		{id: "d", title: "istanbul %x!"},
	}
	query := types.PortalManifestMetadataQuery{
		Kind:    types.PortalManifestMetadataList,
		Keyword: "ISTANBUL %_!",
		Offset:  1,
		Limit:   1,
	}
	ids, total, err := selectManifestMetadata(context.Background(), query, metadataSliceNext(rows))
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Equal(t, []string{"c"}, ids, "title-only, literal wildcard text and Go Unicode lowercase")
	query.Offset = 100
	ids, total, err = selectManifestMetadata(context.Background(), query, metadataSliceNext(rows))
	require.NoError(t, err)
	require.Empty(t, ids)
	require.EqualValues(t, 2, total)
}

func TestPortalManifestMetadataSearchRankUpdatedReferenceOrder(t *testing.T) {
	now := time.Now()
	rows := []manifestMetadataCandidate{
		{id: "a", title: "prefix needle", updated: now},
		{id: "b", title: "needle prefix", updated: now},
		{id: "c", title: "unrelated", file: "NEEDLE", updated: now.Add(-time.Hour)},
		{id: "d", title: "needle", updated: now},
		{id: "e", title: "needle", updated: now},
		{id: "f", title: "unrelated", file: "needle-file", updated: now.Add(time.Hour)},
	}
	query := types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataSearch, Keyword: "needle", Limit: 4}
	ids, total, err := selectManifestMetadata(context.Background(), query, metadataSliceNext(rows))
	require.NoError(t, err)
	require.EqualValues(t, 6, total)
	require.Equal(t, []string{"d", "e", "c", "f"}, ids)
}

func TestPortalManifestMetadataBoundedPageBeyond2048(t *testing.T) {
	i := 0
	next := func() (manifestMetadataCandidate, bool, error) {
		if i == 2049 {
			return manifestMetadataCandidate{}, false, nil
		}
		row := manifestMetadataCandidate{id: fmt.Sprintf("%04d", i), title: "match"}
		i++
		return row, true, nil
	}
	ids, total, err := selectManifestMetadata(
		context.Background(),
		types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataList, Offset: 2040, Limit: 20},
		next,
	)
	require.NoError(t, err)
	require.EqualValues(t, 2049, total)
	require.Len(t, ids, 9)
	require.Equal(t, "2040", ids[0])
	require.Equal(t, "2048", ids[8])
	require.Equal(t, 2049, i, "this explicitly retains O(N) scan cost")
}

func TestPortalManifestMetadataScanErrorsCancellationAndInvalidModes(t *testing.T) {
	query := types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataList, Limit: 20}
	dbErr := errors.New("database scan failed")
	ids, total, err := selectManifestMetadata(
		context.Background(),
		query,
		func() (manifestMetadataCandidate, bool, error) { return manifestMetadataCandidate{}, false, dbErr },
	)
	require.ErrorIs(t, err, dbErr)
	require.Nil(t, ids)
	require.Zero(t, total)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = selectManifestMetadata(ctx, query, metadataSliceNext(nil))
	require.ErrorIs(t, err, context.Canceled)
	query.Kind = ""
	_, _, err = selectManifestMetadata(context.Background(), query, metadataSliceNext(nil))
	require.Error(t, err)
	query.Kind = types.PortalManifestMetadataList
	query.Offset = 999901
	_, _, err = selectManifestMetadata(context.Background(), query, metadataSliceNext(nil))
	require.Error(t, err)
}

func TestPortalManifestMetadataUnfilteredPageDoesNotSanitizeUnselectedTitles(t *testing.T) {
	rows := []manifestMetadataCandidate{{id: "a", title: string([]byte{0xff})}, {id: "b", title: "safe"}}
	ids, total, err := selectManifestMetadata(
		context.Background(),
		types.PortalManifestMetadataQuery{Kind: types.PortalManifestMetadataList, Offset: 1, Limit: 1},
		metadataSliceNext(rows),
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Equal(t, []string{"b"}, ids)
}
