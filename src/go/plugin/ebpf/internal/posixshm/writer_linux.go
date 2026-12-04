//go:build linux && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

// Package posixshm owns the named POSIX generations and headers shared by the
// native eBPF snapshot publishers.
package posixshm

/*
#include <stdlib.h>
#include "posix_shm_linux.h"
*/
import "C"

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// SemaphorePathPrefix is the native libc's path prefix for named semaphore files.
const SemaphorePathPrefix = C.POSIX_SHM_SEM_PATH_PREFIX

type Layout struct {
	RowSize uint32
	MaxRows uint32

	// AllowPartialExistingRows permits recovery of a dead publisher with a
	// complete header and fewer allocated rows than MaxRows. PID v6 consumers
	// accept this layout, while DNS v2 consumers require the full size.
	AllowPartialExistingRows bool
}

// Writer is called under the protocol adapter's lock.
type Writer struct {
	native *C.struct_posix_shm
}

func Open(shm, sem string, layout Layout) (*Writer, error) {
	if strings.ContainsRune(shm, 0) || strings.ContainsRune(sem, 0) {
		return nil, fmt.Errorf("validate SHM object names: %w", syscall.EINVAL)
	}

	shmName := C.CString(shm)
	defer C.free(unsafe.Pointer(shmName))
	semName := C.CString(sem)
	defer C.free(unsafe.Pointer(semName))

	var native *C.struct_posix_shm
	var operation *C.char
	if result := C.posix_shm_open(&native, shmName, semName, C.size_t(layout.RowSize),
		C.uint32_t(layout.MaxRows), C.bool(layout.AllowPartialExistingRows), &operation); result != 0 {
		return nil, fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return &Writer{native: native}, nil
}

// Publish replaces the complete snapshot with a contiguous array of wire rows.
// The bytes are borrowed for the duration of the call and must contain no Go pointers.
func (w *Writer) Publish(rows []byte, flags, updateEvery uint32) error {
	var operation *C.char
	if result := C.posix_shm_publish(w.native, unsafe.Pointer(unsafe.SliceData(rows)), C.size_t(len(rows)),
		C.uint32_t(flags), C.uint32_t(updateEvery), &operation); result != 0 {
		return fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return nil
}

func (w *Writer) Close() {
	C.posix_shm_close(w.native)
	w.native = nil
}
