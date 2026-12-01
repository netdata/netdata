// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

package cachestat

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
	handle *C.struct_nd_cachestat_reader
}

// Open attaches the base CO-RE page-cache probes.
func Open() (Reader, error) {
	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("open kernel symbols: %w", err)
	}
	defer symbols.Close()

	targets, err := resolveTargets(symbols)
	if err != nil {
		return nil, err
	}

	var probes [C.ND_CACHESTAT_COUNTERS]C.struct_nd_cachestat_probe
	for i, target := range targets {
		probes[i].target = C.CString(target.symbol)
		probes[i].program = C.CString(target.program)
		defer C.free(unsafe.Pointer(probes[i].target))
		defer C.free(unsafe.Pointer(probes[i].program))
	}

	var handle *C.struct_nd_cachestat_reader
	var failure C.struct_nd_cachestat_open_error
	if status := C.nd_cachestat_open(&handle, &probes[0], &failure); status != 0 {
		operation := C.GoString(failure.operation)
		err := syscall.Errno(-status)
		if failure.probe_index >= 0 {
			target := targets[failure.probe_index]
			return nil, fmt.Errorf("cachestat: %s %s for %s: %w", operation, target.program, target.symbol, err)
		}
		return nil, fmt.Errorf("cachestat: %s: %w", operation, err)
	}
	return &reader{handle: handle}, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("cachestat reader is closed")
	}

	var snapshot C.struct_nd_cachestat_snapshot
	var key C.uint32_t
	if status := C.nd_cachestat_read(r.handle, &snapshot, &key); status != 0 {
		return Snapshot{}, fmt.Errorf("cachestat: read cstat_global key %d: %w", key, syscall.Errno(-status))
	}

	return Snapshot{
		MarkPageAccessed:   uint64(snapshot.counters[C.ND_CACHESTAT_ACCESSED]),
		MarkBufferDirty:    uint64(snapshot.counters[C.ND_CACHESTAT_BUFFER_DIRTY]),
		AddToPageCacheLru:  uint64(snapshot.counters[C.ND_CACHESTAT_ADDED]),
		AccountPageDirtied: uint64(snapshot.counters[C.ND_CACHESTAT_ACCOUNT_DIRTIED]),
	}, nil
}

func (r *reader) Close() {
	C.nd_cachestat_close(r.handle)
	r.handle = nil
}
