//go:build !windows

package service

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func makeUnsafeSIDKeyFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.Chmod(path, 0o666))
}
