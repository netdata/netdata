// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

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
)

type reader struct {
	handle *C.struct_nd_dcstat_reader
}

type pidReader struct {
	*reader
}

// Open attaches the CO-RE directory-cache probes and optionally enables PID events.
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
	if status := C.nd_dcstat_open(&handle, target, C.bool(collectPIDs), &operation); status != 0 {
		return nil, fmt.Errorf("dcstat: %s (%s, d_lookup): %w", C.GoString(operation), lookupFast, syscall.Errno(-status))
	}
	r := &reader{handle: handle}
	if collectPIDs {
		return &pidReader{reader: r}, nil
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

func (r *pidReader) RunPIDs(ctx context.Context, consume func([]PIDEvent)) error {
	if r.handle == nil {
		return errors.New("dcstat reader is closed")
	}

	batch := make([]PIDEvent, C.ND_DCSTAT_PID_BATCH_SIZE)
	var events *C.struct_nd_dcstat_pid_event
	for ctx.Err() == nil {
		count := C.nd_dcstat_read_pids(r.handle, &events)
		if count < 0 {
			return fmt.Errorf("dcstat: drain PID events: %w", syscall.Errno(-count))
		}
		if count == 0 || ctx.Err() != nil {
			continue
		}

		for i, event := range unsafe.Slice(events, int(count)) {
			batch[i] = PIDEvent{
				TGID:   uint32(event.tgid),
				Time:   uint64(event.time),
				Action: PIDAction(event.action),
			}
		}
		consume(batch[:count])
	}
	return ctx.Err()
}

func (r *reader) Close() {
	C.nd_dcstat_close(r.handle)
	r.handle = nil
}
