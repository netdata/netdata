// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

package cachestat

/*
#include <stdlib.h>
#include "reader_libbpf.h"
*/
import "C"

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"
	"unsafe"
)

type reader struct {
	handle *C.struct_nd_cachestat_reader
}

type threadReader struct {
	*reader
	pids []PIDSnapshot
}

// Open attaches the page-cache probes with optional PID attribution.
func Open(collectPIDs bool) (Reader, error) {
	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("open kernel symbols: %w", err)
	}
	defer symbols.Close()

	targets, err := resolveTargets(symbols)
	if err != nil {
		return nil, err
	}

	if direct, err := openDirectProbes(targets, collectPIDs); direct != nil || err != nil {
		return direct, err
	}

	mode := C.enum_nd_cachestat_mode(C.ND_CACHESTAT_BASE_HOST)
	if collectPIDs {
		mode = C.ND_CACHESTAT_BASE_PID
	}
	r, _, err := openReader(targets, mode)
	if err != nil {
		return nil, err
	}
	if collectPIDs {
		return &threadReader{reader: r}, nil
	}
	return r, nil
}

func openReader(targets [4]probe, mode C.enum_nd_cachestat_mode) (*reader, int, error) {
	var probes [C.ND_CACHESTAT_COUNTERS]C.struct_nd_cachestat_probe
	for i, target := range targets {
		probes[i].target = C.CString(target.symbol)
		probes[i].program = C.CString(target.program)
		defer C.free(unsafe.Pointer(probes[i].target))
		defer C.free(unsafe.Pointer(probes[i].program))
	}

	var handle *C.struct_nd_cachestat_reader
	var countsFD C.int
	var failure C.struct_nd_cachestat_open_error
	if status := C.nd_cachestat_open(&handle, &probes[0], mode, &countsFD, &failure); status != 0 {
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

func (r *threadReader) ReadPIDs() ([]PIDSnapshot, error) {
	if r.handle == nil {
		return nil, errors.New("cachestat reader is closed")
	}

	var result C.struct_nd_cachestat_pid_read
	if status := C.nd_cachestat_read_pids(r.handle, &result); status != 0 {
		return nil, fmt.Errorf("cachestat: %s %d: %w", C.GoString(result.operation), result.key, syscall.Errno(-status))
	}

	items := unsafe.Slice(result.items, int(result.count))
	slices.SortFunc(items, func(a, b C.struct_nd_cachestat_pid_snapshot) int {
		return cmp.Compare(a.tid, b.tid)
	})
	if len(items) < len(r.pids) {
		clear(r.pids[len(items):])
	}
	r.pids = slices.Grow(r.pids[:0], len(items))[:len(items)]
	for i := range items {
		item := &items[i]
		comm := unsafe.Slice((*byte)(unsafe.Pointer(&item.comm[0])), len(item.comm))
		if end := bytes.IndexByte(comm, 0); end >= 0 {
			comm = comm[:end]
		}
		name := r.pids[i].Comm
		if name != string(comm) {
			name = string(comm)
		}
		r.pids[i] = PIDSnapshot{
			TID:      uint32(item.tid),
			TGID:     uint32(item.tgid),
			Comm:     name,
			Created:  uint64(item.created),
			Counters: snapshotFromCounters(item.snapshot.counters[:]),
		}
	}
	return r.pids, nil
}

func (r *threadReader) DeleteTID(tid uint32) error {
	if r.handle == nil {
		return errors.New("cachestat reader is closed")
	}

	if status := C.nd_cachestat_delete_tid(r.handle, C.uint32_t(tid)); status != 0 {
		return fmt.Errorf("cachestat: delete cstat_pid key %d: %w", tid, syscall.Errno(-status))
	}
	return nil
}

func (r *reader) Close() {
	C.nd_cachestat_close(r.handle)
	r.handle = nil
}

func (r *threadReader) Close() {
	r.reader.Close()
	r.pids = nil
}
