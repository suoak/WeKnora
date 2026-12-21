package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiBoundedSourceManifestRequiresExactReviewedMembership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inventory.json")
	for _, raw := range []string{
		`{"tenant":2,"kb":"kb","count":1,"docs":[{"id":"source"}]}`,
		`{"tenant":1,"kb":"other","count":1,"docs":[{"id":"source"}]}`,
		`{"tenant":1,"kb":"kb","count":1,"docs":[{"id":"other"}]}`,
		`{"tenant":1,"kb":"kb","count":2,"docs":[{"id":"source"}]}`,
		`{"tenant":1,"kb":"kb","count":2,"docs":[{"id":"source"},{"id":"source"}]}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(raw), 0600))
		_, err := reviewSourceManifest(path, 1, "kb", "source")
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"tenant":1,"kb":"kb","count":1,"docs":[{"id":"source"}]}`), 0600))
	first, err := reviewSourceManifest(path, 1, "kb", "source")
	require.NoError(t, err)
	require.Len(t, first, 64)
	second, err := reviewSourceManifest(path, 1, "kb", "source")
	require.NoError(t, err)
	require.Equal(t, first, second)
	_, err = reviewSourceManifest("relative.json", 1, "kb", "source")
	require.Error(t, err)
}
