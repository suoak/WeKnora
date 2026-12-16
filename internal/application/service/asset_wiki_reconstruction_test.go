package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiAssetReconstructionOutputContract(t *testing.T) {
	valid := `{"supported":true,"title":"Current B","aliases":["B alias"],"summary":"B","markdown":"# B\nFacts"}`
	supported, title, aliases, _, _, err := parseWikiAssetReconstruction(valid)
	require.True(t, supported)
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
		`{"supported":true,"title":"<a href='/wiki/concept/a'>A</a>","aliases":[],"summary":"B","markdown":"B"}`,
		`{"supported":true,"title":"B","aliases":["[A](wiki/concept/a)"],"summary":"B","markdown":"B"}`,
		valid + `{}`,
	} {
		_, _, _, _, _, err := parseWikiAssetReconstruction(invalid)
		require.Error(t, err, "unsupported or malformed output retains the hold")
	}
}

func TestWikiAssetReconstructionAllowsUnrelatedExternalReference(t *testing.T) {
	supported, _, _, _, content, err := parseWikiAssetReconstruction(
		`{"supported":true,"title":"B","aliases":[],"summary":"B",` +
			`"markdown":"[Quartz](https://en.wikipedia.org/wiki/Quartz)"}`,
	)
	require.NoError(t, err)
	require.True(t, supported)
	require.Contains(t, content, "en.wikipedia.org")
}

func TestWikiAssetReconstructionUnsupportedIsClean(t *testing.T) {
	supported, _, _, _, _, err := parseWikiAssetReconstruction(
		`{"supported":false,"title":"","aliases":[],"summary":"","markdown":""}`,
	)
	require.NoError(t, err)
	require.False(t, supported)
	_, _, _, _, _, err = parseWikiAssetReconstruction(
		`{"supported":false,"title":"old fallback","aliases":[],"summary":"","markdown":""}`,
	)
	require.Error(t, err)
}
