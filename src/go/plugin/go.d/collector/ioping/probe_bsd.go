// SPDX-License-Identifier: GPL-3.0-or-later

//go:build darwin || freebsd

package ioping

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const dirSearchFlag = unix.O_SEARCH

func isDiskDevice(mode uint32) bool {
	// Darwin's block disk uses a separate buffer cache. Use its raw disk device.
	return mode == unix.S_IFCHR
}

func makeReadBuffer(size int) []byte {
	// FreeBSD filesystems can require a page-aligned address for O_DIRECT.
	pageSize := os.Getpagesize()
	data := make([]byte, size+pageSize-1)
	if misalignment := int(uintptr(unsafe.Pointer(&data[0])) % uintptr(pageSize)); misalignment != 0 {
		data = data[pageSize-misalignment:]
	}
	return data[:size:size]
}

// evictCachedRange does nothing: BSD files use descriptor-level cache controls, and raw disks bypass the file cache.
func evictCachedRange(int, int64, int64) error {
	return nil
}

// syncWrite uses fsync: x/sys/unix provides no fdatasync on macOS or FreeBSD.
func syncWrite(fd int) error {
	return unix.Fsync(fd)
}
