package repository

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiSinglePageEpochRetainsMutationAndOwnershipFences(t *testing.T) {
	f := newEnterpriseFixture(t)
	load := func() string {
		version, err := singlePageRefreshEpoch(f.db, 99, "public-kb", "doc")
		require.NoError(t, err)
		return version
	}
	initial := load()
	legacy, _, err := newWikiEpochVersions(f.db, "public-kb", 99, []string{"doc"}).get("doc")
	require.NoError(t, err)
	proof := &wikiGenerationProof{Tenant: 99, KB: "public-kb", Epochs: map[string]string{"doc": legacy}}
	require.NoError(t, singlePageRefreshEpochMatches(f.db, proof, "doc", initial))
	require.NoError(t, singlePageRefreshEpochMatches(f.db, proof, "doc", legacy),
		"an earlier plan can still match the exact live worker representation")
	require.ErrorIs(t, singlePageRefreshEpochMatches(f.db, proof, "doc", "another-version"), ErrWikiMCPInputsChanged)
	for _, query := range []string{
		"UPDATE chunks SET content='changed but same timestamp' WHERE id='chunk'",
		"UPDATE chunks SET is_enabled=false WHERE id='chunk'",
		"UPDATE knowledges SET enable_status='disabled' WHERE id='doc'",
	} {
		require.NoError(t, f.db.Exec(query).Error)
		fresh := load()
		require.NotEqual(t, initial, fresh, "normalization cannot hide a covered mutation")
		require.ErrorIs(t, singlePageRefreshEpochMatches(f.db, proof, "doc", initial), ErrWikiMCPInputsChanged)
		initial = fresh
	}
	require.ErrorIs(t, singlePageRefreshEpochMatches(f.db, proof, "doc", legacy), ErrWikiMCPInputsChanged,
		"a stale captured process-local proof cannot authorize a changed epoch")
	_, err = singlePageRefreshEpoch(f.db, 1, "public-kb", "doc")
	require.Error(t, err)
	_, err = singlePageRefreshEpoch(f.db, 99, "another-kb", "doc")
	require.Error(t, err)
	require.NoError(t, f.db.Exec("DROP TRIGGER document_epoch_chunks_update").Error)
	_, err = singlePageRefreshEpoch(f.db, 99, "public-kb", "doc")
	require.Error(t, err, "epoch trigger coverage is mandatory")
}
