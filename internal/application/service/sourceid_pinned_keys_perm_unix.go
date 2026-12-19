//go:build !windows

package service

import "os"

// sidPinnedKeyFilePermissionsAllowed preserves the original POSIX rule: the
// runtime key file must be a regular file not group/other writable. Identity,
// same-file, size and content checks remain in the loader.
func sidPinnedKeyFilePermissionsAllowed(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o022 == 0
}

func sidPinnedKeyFileACLAllowed(path string, info os.FileInfo) bool {
	return sidPinnedKeyFilePermissionsAllowed(info)
}
