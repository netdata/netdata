// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package pidmap

// #include "reader_libbpf.h"
import "C"

import (
	"context"
	"fmt"
	"syscall"
)

type Counters [C.ND_PID_MAP_MAX_COUNTERS]uint64

// Reader borrows a validated TGID map fd from its attachment.
type Reader[CountersSnapshot any] struct {
	fd     C.int
	name   string
	decode func(Counters) CountersSnapshot
	pids   []Sample[CountersSnapshot]
}

func NewReader[Snapshot any](fd int, name string, decode func(Counters) Snapshot) *Reader[Snapshot] {
	return &Reader[Snapshot]{fd: C.int(fd), name: name, decode: decode}
}

func (r *Reader[Snapshot]) ReadPIDs(ctx context.Context) ([]Sample[Snapshot], error) {
	if r.fd < 0 {
		return nil, fmt.Errorf("%s map is closed", r.name)
	}

	r.pids = r.pids[:0]
	var cursor C.uint32_t
	var batch C.struct_nd_pid_map_batch
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if status := C.nd_pid_map_read_batch(r.fd, cursor, &batch); status != 0 {
			if batch.reading_value {
				return nil, fmt.Errorf("read %s key %d: %w", r.name, batch.key, syscall.Errno(-status))
			}
			return nil, fmt.Errorf("get next %s key after %d: %w", r.name, batch.key, syscall.Errno(-status))
		}
		if len(r.pids)+int(batch.count) > C.ND_PID_MAP_MAX_ROWS {
			return nil, fmt.Errorf("exceeded %s map capacity after key %d", r.name, cursor)
		}
		for i := 0; i < int(batch.count); i++ {
			item := &batch.items[i]
			r.pids = append(r.pids, Sample[Snapshot]{PID: uint32(item.pid), Counters: r.decode(fromC(item.counters))})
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

func (r *Reader[Snapshot]) ReadPID(pid uint32) (Snapshot, error) {
	var zero Snapshot
	if r.fd < 0 {
		return zero, fmt.Errorf("%s map is closed", r.name)
	}

	var counts [C.ND_PID_MAP_MAX_COUNTERS]C.uint64_t
	if status := C.nd_pid_map_read(r.fd, C.uint32_t(pid), &counts[0]); status != 0 {
		return zero, fmt.Errorf("read %s key %d: %w", r.name, pid, syscall.Errno(-status))
	}
	return r.decode(fromC(counts)), nil
}

func (r *Reader[Snapshot]) DeletePID(pid uint32) error {
	if r.fd < 0 {
		return fmt.Errorf("%s map is closed", r.name)
	}

	if status := C.nd_pid_map_delete(r.fd, C.uint32_t(pid)); status != 0 {
		return fmt.Errorf("delete %s key %d: %w", r.name, pid, syscall.Errno(-status))
	}
	return nil
}

// Close invalidates the borrowed descriptor and drops the scan buffer.
func (r *Reader[Snapshot]) Close() {
	r.fd = -1
	r.pids = nil
}

func fromC(counters [C.ND_PID_MAP_MAX_COUNTERS]C.uint64_t) Counters {
	var values Counters
	for i, count := range counters {
		values[i] = uint64(count)
	}
	return values
}
