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
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle *C.struct_nd_cachestat_reader
}

// Open attaches the page-cache probes with optional PID attribution.
func Open(collectPIDs bool) (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("cachestat: %w", err)
	}

	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("open kernel symbols: %w", err)
	}
	defer symbols.Close()

	targets, err := resolveTargets(symbols)
	if err != nil {
		return nil, err
	}

	return openProbes(targets, collectPIDs)
}

func openReader(targets [4]probe, collectPIDs bool) (*reader, int, error) {
	var failure C.struct_nd_cachestat_open_error
	r, fd, err := openReaderOnce(targets, collectPIDs, C.ND_CACHESTAT_KPROBE, &failure)
	if runtime.GOARCH != "riscv64" || !bool(failure.kprobe_rejected) {
		return r, fd, err
	}

	// Some RISC-V kernels only support ftrace at the selected function entries.
	// The first attempt has released all its links and maps.
	for i := range targets {
		targets[i].program = strings.TrimSuffix(targets[i].program, "_kprobe") + "_fentry"
	}
	r, fd, fallbackErr := openReaderOnce(targets, collectPIDs, C.ND_CACHESTAT_FENTRY, &failure)
	if fallbackErr != nil {
		return nil, -1, fmt.Errorf("%w (fentry fallback: %w)", err, fallbackErr)
	}
	return r, fd, nil
}

func openReaderOnce(targets [4]probe, collectPIDs bool, attach C.enum_nd_cachestat_attach, failure *C.struct_nd_cachestat_open_error) (*reader, int, error) {
	var probes [C.ND_CACHESTAT_COUNTERS]C.struct_nd_cachestat_probe
	for i, target := range targets {
		probes[i].target = C.CString(target.symbol)
		probes[i].program = C.CString(target.program)
		defer C.free(unsafe.Pointer(probes[i].target))
		defer C.free(unsafe.Pointer(probes[i].program))
	}

	var handle *C.struct_nd_cachestat_reader
	var countsFD C.int
	if status := C.nd_cachestat_open(&handle, &probes[0], C.bool(collectPIDs), attach, &countsFD, failure); status != 0 {
		operation := C.GoString(failure.operation)
		err := syscall.Errno(-status)
		if failure.probe_index >= 0 {
			target := targets[failure.probe_index]
			return nil, -1, fmt.Errorf("cachestat: %s %s for %s: %w", operation, target.program, target.symbol, err)
		}
		return nil, -1, fmt.Errorf("cachestat: %s: %w", operation, err)
	}
	return &reader{handle: handle}, int(countsFD), nil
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

	return snapshotFromCounters(snapshot.counters[:]), nil
}

func snapshotFromCounters[T ~uint64](counters []T) Snapshot {
	return Snapshot{
		MarkPageAccessed:   uint64(counters[C.ND_CACHESTAT_ACCESSED]),
		MarkBufferDirty:    uint64(counters[C.ND_CACHESTAT_BUFFER_DIRTY]),
		AddToPageCacheLru:  uint64(counters[C.ND_CACHESTAT_ADDED]),
		AccountPageDirtied: uint64(counters[C.ND_CACHESTAT_ACCOUNT_DIRTIED]),
	}
}

func (r *reader) Close() {
	C.nd_cachestat_close(r.handle)
	r.handle = nil
}
