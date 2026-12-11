// SPDX-License-Identifier: GPL-3.0-or-later

package ioping

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

func diskGeometry(fd int) (size, blockSize int64, err error) {
	// DIOCGMEDIASIZE returns off_t, 64 bits even on FreeBSD/386 and FreeBSD/arm.
	var bytes int64
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.DIOCGMEDIASIZE, uintptr(unsafe.Pointer(&bytes))); errno != 0 {
		return 0, 0, errno
	}
	sector, err := unix.IoctlGetInt(fd, unix.DIOCGSECTORSIZE)
	if err != nil {
		return 0, 0, err
	}
	return bytes, int64(sector), nil
}

// configureReadCaching bypasses the buffer cache for file reads. Raw disks bypass it already.
func configureReadCaching(fd int, disk bool) error {
	if disk {
		return nil
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_DIRECT)
	return err
}
