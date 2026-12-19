//go:build windows

package service

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const sidMaxACLBytes = 64 << 10

var sidPinnedErrUnsafe = errors.New("SID runtime key file unavailable or unsafe")

// sidPinnedKeyFilePermissionsAllowed preserves the POSIX intent on Windows
// where FileMode is synthesized: only a regular non-reparse file is eligible;
// handle-bound owner/DACL validation is performed by sidPinnedOpenKeyFile.
func sidPinnedKeyFilePermissionsAllowed(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
}

// sidPinnedKeyFileACLAllowed is an informational path precheck. The loader's
// authority is sidPinnedOpenKeyFile, which validates the SAME opened handle.
func sidPinnedKeyFileACLAllowed(path string, info os.FileInfo) bool {
	if path == "" || !sidPinnedKeyFilePermissionsAllowed(info) {
		return false
	}
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	return err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// sidPinnedOpenKeyFile opens path without following a final reparse point,
// confirms the opened handle itself is a regular non-reparse object matching
// the expected Lstat identity, then validates the current process user's
// ownership and the handle's DACL. Bytes are read from the SAME handle only.
// Every error closes the handle exactly once. No caller callback or race hook
// is used; a path swap between Lstat and open yields a different final handle
// object/ACL/identity and is refused.
func sidPinnedOpenKeyFile(path string, expected os.FileInfo) (f *os.File, err error) {
	if path == "" || expected == nil || !sidPinnedKeyFilePermissionsAllowed(expected) {
		return nil, sidPinnedErrUnsafe
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, sidPinnedErrUnsafe
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		if h != 0 && h != windows.InvalidHandle {
			_ = windows.CloseHandle(h)
		}
		return nil, sidPinnedErrUnsafe
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	if err := sidPinnedHandleACLAllowed(h); err != nil {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	f = os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(expected, after) || after.IsDir() {
		_ = f.Close()
		return nil, sidPinnedErrUnsafe
	}
	return f, nil
}

func sidPinnedHandleACLAllowed(handle windows.Handle) error {
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return sidPinnedErrUnsafe
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !sidValidSID(owner) {
		return sidPinnedErrUnsafe
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil || !owner.Equals(user.User.Sid) {
		return sidPinnedErrUnsafe
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		return sidPinnedErrUnsafe
	}
	// Validate ACL structure bounds before using AceCount.
	if dacl.AceCount > 4096 {
		return sidPinnedErrUnsafe
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		ace, err := sidPinnedACE(dacl, i)
		if err != nil {
			return sidPinnedErrUnsafe
		}
		aceType := ace.Header.AceType
		mask := ace.Mask
		trusted := sidPinnedTrustedPrincipal(owner, ace)
		switch aceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if !trusted && sidPinnedDangerousWriteMask(mask) {
				return sidPinnedErrUnsafe
			}
		case windows.ACCESS_DENIED_ACE_TYPE:
			// A deny ACE cannot grant; only read it safely and ignore for allow policy.
		case 5, 6: // ACCESS_ALLOWED_OBJECT_ACE_TYPE / ACCESS_DENIED_OBJECT_ACE_TYPE
			// Object ACEs on a file object are not accepted: fail closed rather
			// than misparse a variable object SID and miss a write grant.
			return sidPinnedErrUnsafe
		default:
			return sidPinnedErrUnsafe
		}
	}
	return nil
}

func sidValidSID(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	n := windows.GetLengthSid(sid)
	return n >= 8 && n <= 1024
}

// sidPinnedACE extracts an ACE with validated bounds from ACL memory.
func sidPinnedACE(dacl *windows.ACL, index uint32) (*windows.ACCESS_ALLOWED_ACE, error) {
	var raw *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, index, &raw); err != nil || raw == nil {
		return nil, sidPinnedErrUnsafe
	}
	if raw.Header.AceSize < 8 || raw.Header.AceSize > 2048 {
		return nil, sidPinnedErrUnsafe
	}
	return raw, nil
}

func sidPinnedACEPrincipal(raw *windows.ACCESS_ALLOWED_ACE) *windows.SID {
	ptr := (*windows.SID)(unsafe.Pointer(&raw.SidStart))
	if !sidValidSID(ptr) {
		return nil
	}
	return ptr
}

func sidPinnedTrustedPrincipal(owner *windows.SID, ace *windows.ACCESS_ALLOWED_ACE) bool {
	sid := sidPinnedACEPrincipal(ace)
	if sid == nil || owner == nil {
		return false
	}
	if owner.Equals(sid) {
		return true
	}
	// Fixed trusted principals: SYSTEM (S-1-5-18) and built-in Administrators
	// (S-1-5-32-544). No arbitrary owner/service account is trusted by name.
	system, err := windows.StringToSid("S-1-5-18")
	if err == nil && system != nil && sid.Equals(system) {
		return true
	}
	admins, err := windows.StringToSid("S-1-5-32-544")
	return err == nil && admins != nil && sid.Equals(admins)
}

func sidPinnedDangerousWriteMask(mask windows.ACCESS_MASK) bool {
	const (
		fileWriteData   = windows.ACCESS_MASK(0x0002)
		fileAppendData  = windows.ACCESS_MASK(0x0004)
		fileWriteEA     = windows.ACCESS_MASK(0x0010)
		fileDeleteChild = windows.ACCESS_MASK(0x0040)
		deleteRight     = windows.ACCESS_MASK(0x00010000)
		writeDAC        = windows.ACCESS_MASK(0x00040000)
		writeOwner      = windows.ACCESS_MASK(0x00080000)
		genericWrite    = windows.ACCESS_MASK(windows.GENERIC_WRITE)
		genericAll      = windows.ACCESS_MASK(windows.GENERIC_ALL)
		maximumAllowed  = windows.ACCESS_MASK(windows.MAXIMUM_ALLOWED)
	)
	return mask&(fileWriteData|fileAppendData|fileWriteEA|fileDeleteChild|deleteRight|
		writeDAC|writeOwner|genericWrite|genericAll|maximumAllowed) != 0
}
