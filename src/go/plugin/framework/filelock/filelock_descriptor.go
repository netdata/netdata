// SPDX-License-Identifier: GPL-3.0-or-later

//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows

package filelock

import (
	"errors"
	"io"
	"os"
	"runtime"
	"syscall"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

const lockFileMode = 0o600

type descriptorLock struct {
	file *os.File
}

func (l descriptorLock) Close() error {
	// Close the same descriptor even when the explicit unlock fails. Dropping
	// the descriptor also releases its lock once the OS finishes closing it.
	unlockErr := unlockDescriptor(l.file)
	return errors.Join(unlockErr, l.file.Close())
}

func tryLockFile(path string, flags int) (io.Closer, error) {
	if runtime.GOOS == "illumos" {
		flags |= os.O_RDWR
	}
	lock, info, err := openAndTryLock(path, flags)
	// Some Unix network filesystems require a writable descriptor for flock.
	if runtime.GOOS != "windows" && (errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EBADF)) &&
		info != nil && info.Mode().Perm()&lockFileMode == lockFileMode {
		lock, _, err = openAndTryLock(path, flags|os.O_RDWR)
	}
	return lock, err
}

func openAndTryLock(path string, flags int) (io.Closer, os.FileInfo, error) {
	file, err := os.OpenFile(path, flags, lockFileMode)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "lock", Path: path, Err: safefile.ErrNotRegular}
	}
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	locked, err := tryLockDescriptor(file)
	if !locked {
		_ = file.Close()
		return nil, info, err
	}
	return descriptorLock{file: file}, info, nil
}
