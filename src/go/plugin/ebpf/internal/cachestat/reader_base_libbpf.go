// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && !amd64 && !arm64 && cgo && netdata_ebpf_libbpf

package cachestat

// #include "reader_libbpf.h"
import "C"

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"unsafe"
)

type threadReader struct {
	*reader
	pids []PIDSnapshot
}

func openProbes(targets [4]probe, collectPIDs bool) (Reader, error) {
	r, _, err := openReader(targets, collectPIDs)
	if err != nil {
		return nil, err
	}
	if collectPIDs {
		return &threadReader{reader: r}, nil
	}
	return r, nil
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

func (r *threadReader) Close() {
	r.reader.Close()
	r.pids = nil
}
