//go:build windows

package service

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sidPinnedKeyFilePermissionsAllowed preserves the security intent of the
// POSIX mode check on Windows, where os.FileMode permission bits are
// synthesized (0666/0444) and do not describe NTFS ACLs. The runtime key file
// must be a regular non-reparse file owned by the current process user with a
// non-empty DACL granting access only to the owner, SYSTEM and local
// Administrators; any other allow ACE or malformed/non-allow ACE refuses.
func sidPinnedKeyFilePermissionsAllowed(info os.FileInfo) bool {
	// FileInfo alone carries no path/ACL. The Windows loader calls
	// sidPinnedKeyFileACLAllowed with the exact path after Lstat.
	return info != nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
}

// sidPinnedKeyFileACLAllowed checks the actual Windows DACL and reparse
// attribute for the exact path. POSIX hosts use the regular file-mode rule.
func sidPinnedKeyFileACLAllowed(path string, info os.FileInfo) bool {
	if path == "" || info == nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		return false
	}
	ownerSID := owner.String()
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil || ace == nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		if sid != ownerSID && sid != "S-1-5-18" && sid != "S-1-5-32-544" {
			return false
		}
	}
	return true
}
