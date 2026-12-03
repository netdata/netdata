// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package process

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle *C.struct_nd_process_reader
}

// Open attaches scheduler probes and, when requested, native failed-create probes.
func Open(reportErrors bool) (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}

	var r reader
	var operation *C.char
	if status := C.nd_process_open(&r.handle, C.bool(reportErrors), &operation); status != 0 {
		return nil, fmt.Errorf("process: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("process reader is closed")
	}
	var counts [C.ND_PROCESS_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_process_read(r.handle, &counts[0], &failedKey); status != 0 {
		return Snapshot{}, fmt.Errorf("read process_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	return Snapshot{
		Processes: uint64(counts[C.ND_PROCESS_START]),
		Threads:   uint64(counts[C.ND_PROCESS_THREAD_START]),
		Exited:    uint64(counts[C.ND_PROCESS_EXIT]),
		Released:  uint64(counts[C.ND_PROCESS_RELEASE]),
		Failed:    uint64(counts[C.ND_PROCESS_FAILED_CREATE]),
	}, nil
}

func (r *reader) Close() {
	C.nd_process_close(r.handle)
	r.handle = nil
}
