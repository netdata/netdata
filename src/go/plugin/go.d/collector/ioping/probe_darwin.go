// SPDX-License-Identifier: GPL-3.0-or-later

package ioping

import (
	"errors"
	"math"

	"golang.org/x/sys/unix"
)

const (
	// From the macOS SDK's sys/disk.h. macOS int is 64-bit little-endian on both architectures.
	dkIOCGetBlockSize  = 0x40046418 // _IOR('d', 24, uint32_t)
	dkIOCGetBlockCount = 0x40086419 // _IOR('d', 25, uint64_t)
)

func diskGeometry(fd int) (size, blockSize int64, err error) {
	sector, err := unix.IoctlGetInt(fd, dkIOCGetBlockSize)
	if err != nil {
		return 0, 0, err
	}
	count, err := unix.IoctlGetInt(fd, dkIOCGetBlockCount)
	if err != nil {
		return 0, 0, err
	}
	if sector < 1 || count < 0 || count > math.MaxInt64/sector {
		return 0, 0, errors.New("disk device reports invalid geometry")
	}
	return int64(count) * int64(sector), int64(sector), nil
}

// configureReadCaching disables read-ahead and caching for file reads. Raw disks bypass the buffer cache.
func configureReadCaching(fd int, disk bool) error {
	if disk {
		return nil
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_RDAHEAD, 0); err != nil {
		return err
	}
	_, err := unix.FcntlInt(uintptr(fd), unix.F_NOCACHE, 1)
	return err
}
