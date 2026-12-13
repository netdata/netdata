// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package mdflush

/*
#include <stdlib.h>
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle *C.struct_nd_mdflush_reader
}

var errClosed = errors.New("mdflush reader is closed")

// Require checks for running-kernel BTF without probing for the MD target.
func Require() error {
	if err := kernelbtf.Require(); err != nil {
		return fmt.Errorf("mdflush: %w", err)
	}
	return nil
}

// Open attaches to the currently available native MD driver entry point.
func Open() (Reader, error) {
	if err := Require(); err != nil {
		return nil, err
	}

	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("mdflush: open kernel symbols: %w", err)
	}
	defer symbols.Close()

	target, legacy, err := resolveTarget(symbols)
	if err != nil {
		return nil, err
	}

	name := C.CString(target)
	defer C.free(unsafe.Pointer(name))
	var handle *C.struct_nd_mdflush_reader
	var operation *C.char
	if status := C.nd_mdflush_open(&handle, name, C.bool(legacy), &operation); status != 0 {
		return nil, fmt.Errorf("mdflush: %s (%s): %w", C.GoString(operation), target, syscall.Errno(-status))
	}
	return &reader{handle: handle}, nil
}

func (r *reader) Count(device Device) (uint64, error) {
	if r.handle == nil {
		return 0, errClosed
	}

	key := C.struct_nd_mdflush_device{major: C.uint(device.Major), minor: C.uint(device.Minor)}
	var count C.uint64_t
	if status := C.nd_mdflush_count(r.handle, &key, &count); status != 0 {
		return 0, fmt.Errorf("mdflush: read or enroll %d:%d: %w", device.Major, device.Minor, syscall.Errno(-status))
	}
	return uint64(count), nil
}

func (r *reader) Forget(device Device) error {
	if r.handle == nil {
		return errClosed
	}

	key := C.struct_nd_mdflush_device{major: C.uint(device.Major), minor: C.uint(device.Minor)}
	if status := C.nd_mdflush_forget(r.handle, &key); status != 0 {
		return fmt.Errorf("mdflush: forget %d:%d: %w", device.Major, device.Minor, syscall.Errno(-status))
	}
	return nil
}

func (r *reader) Close() {
	C.nd_mdflush_close(r.handle)
	r.handle = nil
}
