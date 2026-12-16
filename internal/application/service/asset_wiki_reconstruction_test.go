package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiAssetReconstructionOutputContract(t *testing.T) {
	valid := `{"supported":true,"title":"Current B","aliases":["B alias"],"summary":"B","markdown":"# B\nFacts"}`
	title, aliases, _, _, err := parseWikiAssetReconstruction(valid)
	require.NoError(t, err)
	require.Equal(t, "Current B", title)
	require.Equal(t, "B alias", aliases[0])
	for _, invalid := range []string{
		`{"supported":true,"summary":"B","markdown":"# B"}`,
		`{"supported":true,"title":"B","aliases":null,"summary":"B","markdown":"# B"}`,
		`{"supported":true,"title":"","aliases":[],"summary":"B","markdown":"# B"}`,
		`{"supported":true,"title":"B","aliases":[""],"summary":"B","markdown":"# B"}`,
		`{"supported":true,"title":"B","aliases":[],"summary":"B","markdown":"[[private-a]]"}`,
		`{"supported":true,"title":"B","aliases":[],"summary":"B","markdown":"[A](/wiki/private-a)"}`,
		`{"supported":false,"title":"","aliases":[],"summary":"","markdown":""}`,
		valid + `{}`,
	} {
		_, _, _, _, err := parseWikiAssetReconstruction(invalid)
		require.Error(t, err, "unsupported or malformed output retains the hold")
	}
}
