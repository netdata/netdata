// SPDX-License-Identifier: GPL-3.0-or-later

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func tryLockDescriptor(file *os.File) (bool, error) {
	// Use the same one-byte range as the existing lock files.
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &windows.Overlapped{})
	switch {
	case err == nil, errors.Is(err, windows.Errno(0)):
		return true, nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return false, nil
	default:
		return false, err
	}
}

func unlockDescriptor(file *os.File) error {
	err := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.Errno(0)) {
		return nil
	}
	return err
}
