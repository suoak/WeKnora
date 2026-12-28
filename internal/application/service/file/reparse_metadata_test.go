package file

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type noReparseIO struct{ interfaces.FileService } // Any provider I/O would panic.
func TestReparseBoundLocalMetadata(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "7", "doc"), 0o700))
	path := filepath.Join(root, "7", "doc", "original.bin")
	require.NoError(t, os.WriteFile(path, []byte("synthetic content must never be read"), 0o600))
	svc := NewBackendScopedFileService("bound", NewLocalFileService(root, ""))
	bound := types.BuildStorageBackendPath("bound", "local://7/doc/original.bin")
	before, err := os.Stat(path)
	require.NoError(t, err)
	for _, c := range []struct {
		name, path string
		tenant     uint64
		want       string
	}{
		{"present", bound, 7, "present"},
		{"missing", types.BuildStorageBackendPath("bound",
			"local://7/doc/missing.bin"), 7, "missing"},
		{"wrong_tenant", bound, 8, "unknown"},
		{"wrong_backend", types.BuildStorageBackendPath("other",
			"local://7/doc/original.bin"), 7, "unknown"},
		{"unbound", "local://7/doc/original.bin", 7, "unknown"},
		{
			"url", "https://synthetic.invalid/body", 7,
			"unknown",
		},
		{"traversal", types.BuildStorageBackendPath("bound", "local://7/doc/../original.bin"), 7, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, CheckBoundLocalMetadata(context.Background(), svc, c.path, c.tenant, "doc"))
		})
	}
	require.Equal(t, "unknown", CheckBoundLocalMetadata(context.Background(), noReparseIO{}, bound, 7, "doc"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Equal(t, "unknown", CheckBoundLocalMetadata(cancelled, svc, bound, 7, "doc"))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.ModTime(), after.ModTime())
	require.Equal(t, before.Size(), after.Size())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "synthetic content must never be read", string(raw)) // test assertion only
}
