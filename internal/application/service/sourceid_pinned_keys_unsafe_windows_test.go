//go:build windows

package service

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// makeUnsafeSIDKeyFile makes the synthetic runtime key file genuinely
// world-writable on Windows by granting Everyone full control via a real
// DACL, rather than relying on synthesized FileMode bits.
func makeUnsafeSIDKeyFile(t *testing.T, path string) {
	t.Helper()
	everyone, err := windows.StringToSid("S-1-1-0")
	require.NoError(t, err)
	sd, err := windows.SecurityDescriptorFromString("D:(A;;FA;;;WD)(A;;FA;;;OW)")
	_ = everyone
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
	_ = os.Chmod(path, 0o666)
}
