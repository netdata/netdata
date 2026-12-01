// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

package fd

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
)

type reader struct {
	handle *C.struct_nd_fd_reader
}

// Open attaches the CO-RE file descriptor probes.
func Open() (Reader, error) {
	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("fd: open kernel symbols: %w", err)
	}
	defer symbols.Close()

	targets, err := resolveTargets(symbols)
	if err != nil {
		return nil, err
	}

	target := C.CString(targets.open)
	defer C.free(unsafe.Pointer(target))
	var handle *C.struct_nd_fd_reader
	var operation *C.char
	if status := C.nd_fd_open(&handle, target, C.bool(targets.compatClose), &operation); status != 0 {
		return nil, fmt.Errorf(
			"fd: %s (open target %s): %w",
			C.GoString(operation),
			targets.open,
			syscall.Errno(-status),
		)
	}
	return &reader{
		handle: handle,
	}, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("fd reader is closed")
	}

	var snapshot C.struct_nd_fd_snapshot
	var key C.uint32_t
	if status := C.nd_fd_read(r.handle, &snapshot, &key); status != 0 {
		return Snapshot{}, fmt.Errorf("fd: read tbl_fd_global key %d: %w", key, syscall.Errno(-status))
	}

	return Snapshot{
		Open:        uint64(snapshot.counters[C.ND_FD_OPEN]),
		OpenErrors:  uint64(snapshot.counters[C.ND_FD_OPEN_ERRORS]),
		Close:       uint64(snapshot.counters[C.ND_FD_CLOSE]),
		CloseErrors: uint64(snapshot.counters[C.ND_FD_CLOSE_ERRORS]),
	}, nil
}

func (r *reader) Close() {
	C.nd_fd_close(r.handle)
	r.handle = nil
}
