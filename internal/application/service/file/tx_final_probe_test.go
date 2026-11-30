//go:build portal_tx_final_probe

package file

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type txProbeCatalog struct {
	interfaces.ResourceCatalog
	calls int
	path  string
}

func (s *txProbeCatalog) ResolvePath(context.Context, string) (string, *types.StoredResource, error) {
	s.calls++
	return s.path, nil, nil
}

func TestTxFinalFileRebindingDoesNotRetainOriginalCatalog(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "synthetic.txt")
	require.NoError(t, os.WriteFile(path, []byte("synthetic fixture"), 0600))
	old := &txProbeCatalog{path: "must-not-be-used"}
	fresh := &txProbeCatalog{path: path}
	source := NewResourceCatalogFileService(NewLocalFileService(root, ""), old)
	owned, err := RebindLocalFinalProbe(source, fresh)
	require.NoError(t, err)
	require.Zero(t, old.calls)
	require.Zero(t, fresh.calls, "constructor must not read authority")
	reader, err := owned.GetFile(context.Background(), "resource://synthetic")
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, "synthetic fixture", string(data))
	require.Zero(t, old.calls)
	require.Equal(t, 1, fresh.calls)
}

func TestTxFinalUnknownFileAdapterFailsClosed(t *testing.T) {
	for _, source := range []interfaces.FileService{nil, &DummyFileService{}} {
		owned, err := RebindLocalFinalProbe(source, &txProbeCatalog{})
		require.Error(t, err)
		require.Nil(t, owned)
	}
}
