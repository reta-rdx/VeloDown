//go:build !windows

package util

import (
	"errors"
	"os"
	"syscall"
)

// RenameNoReplace atomically moves src to dst without overwriting an existing destination file.
// Falls back cleanly on POSIX filesystems without hardlink support (FAT32, exFAT, SMB, FUSE).
func RenameNoReplace(src, dst string) error {
	if err := os.Link(src, dst); err != nil {
		if errors.Is(err, syscall.EPERM) ||
			errors.Is(err, syscall.ENOTSUP) ||
			errors.Is(err, syscall.EOPNOTSUPP) ||
			errors.Is(err, syscall.EXDEV) ||
			errors.Is(err, errors.ErrUnsupported) {
			if _, serr := os.Lstat(dst); serr == nil {
				return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
			} else if !os.IsNotExist(serr) {
				return serr
			}
			return os.Rename(src, dst)
		}
		return err
	}
	if err := os.Remove(src); err != nil {
		return err
	}
	return nil
}

// SetSparseFile is a no-op on POSIX filesystems, which allocate sparse holes natively.
func SetSparseFile(_ *os.File) {}
