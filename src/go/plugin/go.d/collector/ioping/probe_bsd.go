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

// BSD files use descriptor-level cache controls, and raw disks bypass the file cache.
func prepareRead(_ int, _, _ int64) error {
	return nil
}

// The legacy probe used fsync on both macOS and FreeBSD.
func syncProbeWrite(fd int) error {
	return unix.Fsync(fd)
}
