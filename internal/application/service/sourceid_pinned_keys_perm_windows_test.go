//go:build windows

package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/privatefile"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func sidTestSetDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
}

func sidTestPrivateFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, privatefile.WriteFile(path, []byte(`{"synthetic":true}`), 0o600))
	return path
}

func sidTestOpenAllowed(t *testing.T, path string, want bool) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	opened, err := sidPinnedOpenKeyFile(path, info)
	if want {
		require.NoError(t, err)
		require.NotNil(t, opened)
		if opened != nil {
			_ = opened.Close()
		}
	} else {
		require.Error(t, err)
		require.Nil(t, opened, "refused open must close the handle and return no file")
	}
}

func TestSIDPinnedKeyHandleACLAllowsPrivateOwnerAndReadOnlyUntrusted(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	owner := user.User.Sid.String()
	base := "D:P(A;;FA;;;" + owner + ")(A;;FA;;;SY)(A;;FA;;;BA)"

	t.Run("private_owner", func(t *testing.T) {
		path := sidTestPrivateFile(t, "private.json")
		sidTestSetDACL(t, path, base)
		sidTestOpenAllowed(t, path, true)
	})
	for name, ace := range map[string]string{
		"untrusted_read_generic": "(A;;FR;;;WD)",
		"untrusted_read_data":    "(A;;0x120089;;;WD)",
		"untrusted_deny_only":    "(D;;FW;;;WD)(A;;FR;;;WD)",
	} {
		t.Run(name, func(t *testing.T) {
			path := sidTestPrivateFile(t, name+".json")
			sidTestSetDACL(t, path, base+ace)
			sidTestOpenAllowed(t, path, true)
		})
	}
	t.Run("empty_dacl_is_unreachable", func(t *testing.T) {
		path := sidTestPrivateFile(t, "empty.json")
		// Protected empty DACL grants no one access; normal open must fail and
		// must not be treated as a valid key file.
		sidTestSetDACL(t, path, "D:P")
		sidTestOpenAllowed(t, path, false)
	})
}

func TestSIDPinnedKeyHandleACLRefusesUntrustedDangerousRights(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	owner := user.User.Sid.String()
	base := "D:P(A;;FA;;;" + owner + ")(A;;FA;;;SY)(A;;FA;;;BA)"
	for name, ace := range map[string]string{
		"write_data":       "(A;;0x00000002;;;WD)",
		"append_data":      "(A;;0x00000004;;;WD)",
		"write_ea":         "(A;;0x00000010;;;WD)",
		"write_attributes": "(A;;0x00000100;;;WD)",
		"mixed_0x00120100": "(A;;0x00120100;;;WD)",
		"delete_child":     "(A;;0x00000040;;;WD)",
		"delete":           "(A;;0x00010000;;;WD)",
		"write_dac":        "(A;;0x00040000;;;WD)",
		"write_owner":      "(A;;0x00080000;;;WD)",
		"generic_write":    "(A;;GW;;;WD)",
		"generic_all":      "(A;;GA;;;WD)",
		"full_control":     "(A;;FA;;;WD)",
	} {
		t.Run(name, func(t *testing.T) {
			path := sidTestPrivateFile(t, name+".json")
			sidTestSetDACL(t, path, base+ace)
			info, err := os.Lstat(path)
			require.NoError(t, err)
			// Direct helper validation must refuse undefined untrusted write
			// even if a normal read-open would succeed.
			require.Error(t, sidPinnedHandleACLCheckPathForTest(t, path, info))
			sidTestOpenAllowed(t, path, false)
		})
	}
}

func TestSIDPinnedKeyMaskClassifierTreatsMaximumAllowedAsDangerous(t *testing.T) {
	require.True(t, sidPinnedDangerousWriteMask(windows.MAXIMUM_ALLOWED))
	require.False(t, sidPinnedDangerousWriteMask(windows.READ_CONTROL|windows.SYNCHRONIZE|0x1))
	require.False(t, sidPinnedDangerousWriteMask(0x120089))
}

func TestSIDPinnedKeyHandleACLRefusesReplacedIdentity(t *testing.T) {
	first := sidTestPrivateFile(t, "first.json")
	second := sidTestPrivateFile(t, "second.json")
	opened, err := sidPinnedOpenKeyFile(first, nil)
	require.NoError(t, err)
	identity := opened.identity
	_ = opened.Close()
	// Replace the same path with a distinct file after baseline capture; the
	// eager volume/file-index stability check must refuse the old identity.
	require.NoError(t, os.Remove(first))
	require.NoError(t, os.Rename(second, first))
	p, err := windows.UTF16PtrFromString(first)
	require.NoError(t, err)
	require.Error(t, sidPinnedVerifyPathStability(p, identity, 18),
		"same-path replacement must not match the captured eager identity")
	openedNew, err := sidPinnedOpenKeyFile(first, nil)
	require.NoError(t, err, "new replacement file itself can be validated as a new baseline")
	require.NotEqual(t, identity, openedNew.identity)
	_ = openedNew.Close()
}

func sidPinnedHandleACLCheckPathForTest(t *testing.T, path string, info os.FileInfo) error {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return sidPinnedErrUnsafe
	}
	defer f.Close()
	_ = info
	h := windows.Handle(f.Fd())
	return sidPinnedHandleACLAllowed(h)
}

func TestSIDPinnedKeyACESIDBoundsFailClosed(t *testing.T) {
	fixed := make([]byte, 8+8)
	fixed[0] = 0    // ACCESS_ALLOWED_ACE_TYPE
	fixed[4] = 0x02 // write data
	fixed[8] = 1    // SID revision
	fixed[9] = 0    // zero subauthorities => SID length 8
	if _, err := sidPinnedACESID(fixed); err != nil {
		t.Fatalf("minimum valid SID shape should parse: %v", err)
	}
	bad := map[string][]byte{
		"short_header":     append([]byte(nil), fixed[:7]...),
		"bad_revision":     append([]byte(nil), fixed...),
		"subauth_overflow": append([]byte(nil), fixed...),
		"truncated_sid":    append([]byte(nil), fixed...),
		"sid_too_long":     append([]byte(nil), fixed...),
	}
	bad["bad_revision"][8] = 2
	bad["subauth_overflow"][9] = 16
	bad["truncated_sid"][9] = 2
	bad["sid_too_long"][9] = 1
	for name, b := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := sidPinnedACESID(b); err == nil {
				t.Fatalf("%s must fail closed", name)
			}
		})
	}
	// A valid two-subauth SID fits exactly in 24 bytes (8 prefix + 8+8).
	two := make([]byte, 24)
	two[8], two[9] = 1, 2
	if _, err := sidPinnedACESID(two); err != nil {
		t.Fatalf("valid two-subauth SID shape rejected: %v", err)
	}
}

func TestSIDPinnedKeyOpenRefusesFinalReparseSubstitution(t *testing.T) {
	dir := t.TempDir()
	target := sidTestPrivateFile(t, "target.json")
	link := filepath.Join(dir, "final.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("Windows symlink creation prerequisite unavailable: %v", err)
	}
	info, err := os.Lstat(target)
	require.NoError(t, err)
	_, err = sidPinnedOpenKeyFile(link, info)
	require.Error(t, err, "final reparse substitution must refuse")
	sidTestOpenAllowed(t, target, true)
}

func TestSIDPinnedKeyOpenClosesOnErrors(t *testing.T) {
	// A mismatched identity / unsafe ACL must return no file handle and must
	// not leak the opened handle; repeated calls remain deterministic.
	for i := 0; i < 3; i++ {
		path := sidTestPrivateFile(t, "acl.json")
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		require.NoError(t, err)
		base := "D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)(A;;FA;;;BA)"
		sidTestSetDACL(t, path, base+"(A;;0x00120100;;;WD)")
		info, err := os.Lstat(path)
		require.NoError(t, err)
		f, err := sidPinnedOpenKeyFile(path, info)
		require.Error(t, err)
		require.Nil(t, f)
	}
}
