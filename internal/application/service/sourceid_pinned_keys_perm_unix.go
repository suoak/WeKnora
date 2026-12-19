//go:build !windows

package service

import (
	"errors"
	"os"
)

// sidPinnedKeyFilePermissionsAllowed preserves the original POSIX rule: the
// runtime key file must be a regular file not group/other writable. Identity,
// same-file, size and content checks remain in the loader.
func sidPinnedKeyFilePermissionsAllowed(info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o022 == 0
}

func sidPinnedKeyFileACLAllowed(path string, info os.FileInfo) bool {
	return sidPinnedKeyFilePermissionsAllowed(info)
}

// sidPinnedOpenKeyFile opens the exact path and verifies the opened file is
// still the same regular object seen by the caller's Lstat. POSIX mode bits
// bind on the same inode; no ACL path swap is involved.
func sidPinnedOpenKeyFile(path string, expected os.FileInfo) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(expected, after) || !sidPinnedKeyFilePermissionsAllowed(after) {
		_ = f.Close()
		return nil, errors.New("SID runtime key file unavailable or unsafe")
	}
	return f, nil
}
