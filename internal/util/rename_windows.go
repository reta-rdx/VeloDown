//go:build windows

package util

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// RenameNoReplace atomically moves src to dst without overwriting an existing destination file.
// Uses MoveFileExW with flags=0 (omitting MOVEFILE_REPLACE_EXISTING) so TOCTOU races never clobber files.
func RenameNoReplace(src, dst string) error {
	srcPtr, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	err = windows.MoveFileEx(srcPtr, dstPtr, 0)
	if err != nil {
		if err == windows.ERROR_ALREADY_EXISTS || err == windows.ERROR_FILE_EXISTS {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
		}
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	return nil
}

// SetSparseFile marks an open NTFS file as sparse (FSCTL_SET_SPARSE) so multi-segment WriteAt
// at high offsets does not trigger synchronous zero-fill stalls or premature disk exhaustion.
func SetSparseFile(f *os.File) {
	if f == nil {
		return
	}
	const fsctlSetSparse = 0x000900c4
	var bytesReturned uint32
	_ = windows.DeviceIoControl(
		windows.Handle(f.Fd()),
		fsctlSetSparse,
		nil, 0,
		nil, 0,
		&bytesReturned,
		nil,
	)
}

var _ = syscall.ENOENT
