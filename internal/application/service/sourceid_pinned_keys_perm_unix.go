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

// sidPinnedOpenedKey is a validated opened file together with its POSIX
// Lstat/opened identity baseline. POSIX inode identity is in FileInfo, not a
// lazy Windows path lookup, so checking the opened file.Stat against the
// baseline captures the same object; Recheck verifies the path still names
// that inode after bytes are read.
type sidPinnedOpenedKey struct {
	file     *os.File
	path     string
	expected os.FileInfo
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

func sidPinnedOpenKeyFile(path string, expected os.FileInfo) (*sidPinnedOpenedKey, error) {
	if path == "" || expected == nil || !sidPinnedKeyFilePermissionsAllowed(expected) {
		return nil, errors.New("SID runtime key file unavailable or unsafe")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("SID runtime key file unavailable or unsafe")
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(expected, after) || !sidPinnedKeyFilePermissionsAllowed(after) {
		_ = f.Close()
		return nil, errors.New("SID runtime key file unavailable or unsafe")
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(expected, current) {
		_ = f.Close()
		return nil, errors.New("SID runtime key file unavailable or unsafe")
	}
	return &sidPinnedOpenedKey{file: f, path: path, expected: expected}, nil
}

func (k *sidPinnedOpenedKey) Recheck() error {
	if k == nil || k.file == nil || k.path == "" || k.expected == nil {
		return errors.New("SID runtime key file unavailable or unsafe")
	}
	after, err := k.file.Stat()
	if err != nil || !os.SameFile(k.expected, after) {
		return errors.New("SID runtime key file unavailable or unsafe")
	}
	current, err := os.Lstat(k.path)
	if err != nil || !os.SameFile(k.expected, current) {
		return errors.New("SID runtime key file unavailable or unsafe")
	}
	return nil
}
