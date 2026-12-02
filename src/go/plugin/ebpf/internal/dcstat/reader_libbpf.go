// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package dcstat

/*
#include <stdlib.h>
#include "reader_libbpf.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
)

type reader struct {
	handle *C.struct_nd_dcstat_reader
}

type pidReader struct {
	*pidring.Reader
	*reader
}

type pidMapReader struct {
	*reader
	pids []PIDSnapshot
}

// Open attaches the CO-RE directory-cache probes with optional PID attribution.
func Open(collectPIDs bool) (Reader, error) {
	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("dcstat: open kernel symbols: %w", err)
	}
	defer symbols.Close()

	lookupFast, err := resolveTargets(symbols)
	if err != nil {
		return nil, err
	}

	target := C.CString(lookupFast)
	defer C.free(unsafe.Pointer(target))
	var handle *C.struct_nd_dcstat_reader
	var operation *C.char
	var eventsFD C.int
	if status := C.nd_dcstat_open(&handle, target, C.bool(collectPIDs), &eventsFD, &operation); status != 0 {
		return nil, fmt.Errorf("dcstat: %s (%s, d_lookup): %w", C.GoString(operation), lookupFast, syscall.Errno(-status))
	}
	r := &reader{handle: handle}
	if eventsFD >= 0 {
		events, err := pidring.Open(int(eventsFD), PIDSlowMiss)
		if err != nil {
			r.Close()
			return nil, fmt.Errorf("dcstat: %w", err)
		}
		return &pidReader{Reader: events, reader: r}, nil
	}
	if collectPIDs {
		return &pidMapReader{reader: r}, nil
	}
	return r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("dcstat reader is closed")
	}

	var snapshot C.struct_nd_dcstat_snapshot
	var key C.uint32_t
	if status := C.nd_dcstat_read(r.handle, &snapshot, &key); status != 0 {
		return Snapshot{}, fmt.Errorf("dcstat: read dcstat_global key %d: %w", key, syscall.Errno(-status))
	}

	return Snapshot{
		Reference: uint64(snapshot.counters[C.ND_DCSTAT_REFERENCE]),
		Slow:      uint64(snapshot.counters[C.ND_DCSTAT_SLOW]),
		Miss:      uint64(snapshot.counters[C.ND_DCSTAT_MISS]),
	}, nil
}

func (r *reader) Close() {
	C.nd_dcstat_close(r.handle)
	r.handle = nil
}

func (r *pidReader) Close() {
	r.Reader.Close()
	r.reader.Close()
}

func (r *pidMapReader) ReadPIDs(ctx context.Context) ([]PIDSnapshot, error) {
	if r.handle == nil {
		return nil, errors.New("dcstat reader is closed")
	}

	r.pids = r.pids[:0]
	var cursor C.uint32_t
	var batch C.struct_nd_dcstat_pid_batch
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if status := C.nd_dcstat_read_pid_batch(r.handle, cursor, &batch); status != 0 {
			return nil, fmt.Errorf("dcstat: %s %d: %w", C.GoString(batch.operation), batch.key, syscall.Errno(-status))
		}
		if len(r.pids)+int(batch.count) > C.ND_DCSTAT_PID_MAX_ROWS {
			return nil, fmt.Errorf("dcstat: exceeded dc_pid_counts map capacity after key %d", cursor)
		}
		for i := 0; i < int(batch.count); i++ {
			item := &batch.items[i]
			r.pids = append(r.pids, PIDSnapshot{PID: uint32(item.pid), Counters: pidCounters(item.counters)})
			cursor = item.pid
		}
		if batch.done {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return r.pids, nil
		}
	}
}

func (r *pidMapReader) ReadPID(pid uint32) (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("dcstat reader is closed")
	}

	var counts C.struct_nd_dcstat_pid_counters
	if status := C.nd_dcstat_read_pid(r.handle, C.uint32_t(pid), &counts); status != 0 {
		return Snapshot{}, fmt.Errorf("dcstat: read dc_pid_counts key %d: %w", pid, syscall.Errno(-status))
	}
	return pidCounters(counts), nil
}

func (r *pidMapReader) DeletePID(pid uint32) error {
	if r.handle == nil {
		return errors.New("dcstat reader is closed")
	}

	if status := C.nd_dcstat_delete_pid(r.handle, C.uint32_t(pid)); status != 0 {
		return fmt.Errorf("dcstat: delete dc_pid_counts key %d: %w", pid, syscall.Errno(-status))
	}
	return nil
}

func pidCounters(counts C.struct_nd_dcstat_pid_counters) Snapshot {
	return Snapshot{
		Reference: uint64(counts.reference),
		Slow:      uint64(counts.slow_hit) + uint64(counts.miss),
		Miss:      uint64(counts.miss),
	}
}

func (r *pidMapReader) Close() {
	r.reader.Close()
	r.pids = nil
}
