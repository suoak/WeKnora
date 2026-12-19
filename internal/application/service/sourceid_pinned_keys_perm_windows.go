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

// sidPinnedFileIdentity is the explicit eager identity of a secured open
// handle (volume serial + file index). It is captured with
// GetFileInformationByHandle from the handle itself and never re-derived from
// a lazy path-based os.FileInfo.
type sidPinnedFileIdentity struct {
	volume uint32
	index  uint64
}

type sidPinnedKeyFile struct {
	file *os.File
	size int64
	id   sidPinnedFileIdentity
}

func sidPinnedHandleIdentity(h windows.Handle) (sidPinnedKeyFile, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return sidPinnedKeyFile{}, sidPinnedErrUnsafe
	}
	id := sidPinnedFileIdentity{
		volume: info.VolumeSerialNumber,
		index:  uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
	}
	if id.volume == 0 || id.index == 0 {
		return sidPinnedKeyFile{}, sidPinnedErrUnsafe
	}
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	if size < 0 || size > sidPinnedMaxBytes {
		return sidPinnedKeyFile{}, sidPinnedErrUnsafe
	}
	return sidPinnedKeyFile{file: nil, size: size, id: id}, nil
}

// sidPinnedOpenedKey is a validated secured read handle together with its
// eager identity and path-stability baseline. Bytes are read from File(); the
// loader must call Recheck after reading and Close on all exits.
type sidPinnedOpenedKey struct {
	file     *os.File
	path     string
	identity sidPinnedFileIdentity
	size     int64
}

func (k *sidPinnedOpenedKey) File() *os.File {
	if k == nil {
		return nil
	}
	return k.file
}

func (k *sidPinnedOpenedKey) Close() error {
	if k == nil || k.file == nil {
		return nil
	}
	return k.file.Close()
}

func sidPinnedOpenRaw(p *uint16) (windows.Handle, error) {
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
		return 0, sidPinnedErrUnsafe
	}
	return h, nil
}

func sidPinnedVerifyPathStability(p *uint16, want sidPinnedFileIdentity, wantSize int64) error {
	h, err := sidPinnedOpenRaw(p)
	if err != nil {
		return sidPinnedErrUnsafe
	}
	current, idErr := sidPinnedHandleIdentity(h)
	closeErr := windows.CloseHandle(h)
	if idErr != nil || closeErr != nil {
		return sidPinnedErrUnsafe
	}
	if current.id != want || current.size != wantSize {
		return sidPinnedErrUnsafe
	}
	return nil
}

// sidPinnedOpenKeyFile opens path without following a final reparse point,
// checks the opened handle is a regular non-reparse object with a captured
// eager volume/file-index identity and bounded size, validates the current
// process user's ownership and handle DACL, then captures a second secured
// handle at the same path to require path stability (same eager identity).
// Bytes must be read only from the returned validated handle and Recheck must
// run after reading. Every error closes every handle exactly once.
func sidPinnedOpenKeyFile(path string, _ os.FileInfo) (*sidPinnedOpenedKey, error) {
	if path == "" {
		return nil, sidPinnedErrUnsafe
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, sidPinnedErrUnsafe
	}
	h, err := sidPinnedOpenRaw(p)
	if err != nil {
		return nil, sidPinnedErrUnsafe
	}
	captured, err := sidPinnedHandleIdentity(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	if err := sidPinnedHandleACLAllowed(h); err != nil {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	f := os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, sidPinnedErrUnsafe
	}
	if err := sidPinnedVerifyPathStability(p, captured.id, captured.size); err != nil {
		_ = f.Close()
		return nil, sidPinnedErrUnsafe
	}
	return &sidPinnedOpenedKey{file: f, path: path, identity: captured.id, size: captured.size}, nil
}

func (k *sidPinnedOpenedKey) Recheck() error {
	if k == nil || k.file == nil || k.path == "" {
		return sidPinnedErrUnsafe
	}
	h := windows.Handle(k.file.Fd())
	current, err := sidPinnedHandleIdentity(h)
	if err != nil || current.id != k.identity || current.size != k.size {
		return sidPinnedErrUnsafe
	}
	p, err := windows.UTF16PtrFromString(k.path)
	if err != nil {
		return sidPinnedErrUnsafe
	}
	return sidPinnedVerifyPathStability(p, k.identity, k.size)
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
	// Supported ownership scope is deliberately fail-closed: the key file
	// must be owned by the current process user. SYSTEM/Administrators-owned
	// files are not accepted here (stricter availability, never broader
	// authorization) unless a concrete deployment requirement is reviewed.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil || !owner.Equals(user.User.Sid) {
		return sidPinnedErrUnsafe
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount == 0 {
		return sidPinnedErrUnsafe
	}
	header := (*sidACLHeader)(unsafe.Pointer(dacl))
	if int(header.Size) < 8 || int(header.Size) > sidMaxACLBytes || header.AceCount > 4096 ||
		uint32(header.AceCount) != uint32(dacl.AceCount) {
		return sidPinnedErrUnsafe
	}
	remaining := uint32(header.Size) - 8
	var consumed uint32
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		ace, err := sidPinnedACE(dacl, i)
		if err != nil {
			return sidPinnedErrUnsafe
		}
		size := uint32(ace.Header.AceSize)
		if size > remaining-consumed {
			return sidPinnedErrUnsafe
		}
		aceBytes := unsafe.Slice((*byte)(unsafe.Pointer(ace)), size)
		aceType := ace.Header.AceType
		switch aceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			sid, err := sidPinnedACESID(aceBytes)
			if err != nil {
				return sidPinnedErrUnsafe
			}
			if !sidPinnedTrustedPrincipal(owner, sid) && sidPinnedDangerousWriteMask(ace.Mask) {
				return sidPinnedErrUnsafe
			}
		case windows.ACCESS_DENIED_ACE_TYPE:
			if _, err := sidPinnedACESID(aceBytes); err != nil {
				return sidPinnedErrUnsafe
			}
		case 5, 6: // ACCESS_ALLOWED_OBJECT_ACE_TYPE / ACCESS_DENIED_OBJECT_ACE_TYPE
			// Object ACEs are variable-length with optional GUID prefixes;
			// refuse them fail-closed rather than misparse a SID bit.
			return sidPinnedErrUnsafe
		default:
			return sidPinnedErrUnsafe
		}
		consumed += size
	}
	if consumed != remaining {
		return sidPinnedErrUnsafe
	}
	return nil
}

type sidACLHeader struct {
	Revision byte
	Sbz1     byte
	Size     uint16
	AceCount uint16
	Sbz2     uint16
}

func sidValidSID(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	if !sid.IsValid() {
		return false
	}
	n := sid.Len()
	return n >= 8 && n <= 1024
}

// sidPinnedACE extracts an ACE pointer after checking the fixed header bounds.
// Layout, SID-length and ACL-total bounds are verified by the caller.
func sidPinnedACE(dacl *windows.ACL, index uint32) (*windows.ACCESS_ALLOWED_ACE, error) {
	var raw *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, index, &raw); err != nil || raw == nil {
		return nil, sidPinnedErrUnsafe
	}
	if raw.Header.AceSize < 16 || raw.Header.AceSize > 2048 {
		return nil, sidPinnedErrUnsafe
	}
	return raw, nil
}

// sidPinnedACESID validates the fixed ACE prefix and SID layout before any SID
// dereference. Minimum SID is 8 bytes (revision, subauthority count, 6-byte
// authority); maximum subauthority count is 15 (8+60=68 bytes).
func sidPinnedACESID(ace []byte) (*windows.SID, error) {
	if len(ace) < 16 || len(ace) > 2048 {
		return nil, sidPinnedErrUnsafe
	}
	sidStart := 8 // ACE_HEADER (4) + ACCESS_MASK (4)
	if len(ace) < sidStart+8 {
		return nil, sidPinnedErrUnsafe
	}
	sidBytes := ace[sidStart:]
	if sidBytes[0] != 1 || sidBytes[1] > 15 {
		return nil, sidPinnedErrUnsafe
	}
	sidLen := 8 + 4*int(sidBytes[1])
	if sidLen > len(sidBytes) || sidLen < 8 {
		return nil, sidPinnedErrUnsafe
	}
	sid := (*windows.SID)(unsafe.Pointer(&ace[sidStart]))
	if !sid.IsValid() || sid.Len() != sidLen {
		return nil, sidPinnedErrUnsafe
	}
	return sid, nil
}

func sidPinnedTrustedPrincipal(owner, sid *windows.SID) bool {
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
		fileWriteAttr   = windows.ACCESS_MASK(0x0100)
		deleteRight     = windows.ACCESS_MASK(0x00010000)
		writeDAC        = windows.ACCESS_MASK(0x00040000)
		writeOwner      = windows.ACCESS_MASK(0x00080000)
		genericWrite    = windows.ACCESS_MASK(windows.GENERIC_WRITE)
		genericAll      = windows.ACCESS_MASK(windows.GENERIC_ALL)
		maximumAllowed  = windows.ACCESS_MASK(windows.MAXIMUM_ALLOWED)
	)
	return mask&(fileWriteData|fileAppendData|fileWriteEA|fileDeleteChild|fileWriteAttr|
		deleteRight|writeDAC|writeOwner|genericWrite|genericAll|maximumAllowed) != 0
}
