// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package pidring

// #include "ring.h"
import "C"

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// Reader borrows the map fd. Stop the drain before closing the reader and map.
type Reader struct {
	handle *C.struct_nd_pid_ring
}

func Open(fd int, maxAction Action) (*Reader, error) {
	var handle *C.struct_nd_pid_ring
	if status := C.nd_pid_ring_open(&handle, C.int(fd), C.uint8_t(maxAction)); status != 0 {
		return nil, fmt.Errorf("open PID ring: %w", syscall.Errno(-status))
	}
	return &Reader{handle: handle}, nil
}

func (r *Reader) RunPIDs(ctx context.Context, consume func([]Event)) error {
	if r.handle == nil {
		return errors.New("PID ring is closed")
	}

	batch := make([]Event, C.ND_PID_BATCH_SIZE)
	var events *C.struct_nd_pid_event
	for ctx.Err() == nil {
		count := C.nd_pid_ring_read(r.handle, &events)
		if count < 0 {
			return fmt.Errorf("drain PID events: %w", syscall.Errno(-count))
		}
		if count == 0 || ctx.Err() != nil {
			continue
		}

		for i, event := range unsafe.Slice(events, int(count)) {
			batch[i] = Event{
				TGID:   uint32(event.tgid),
				Time:   uint64(event.time),
				Action: Action(event.action),
				Error:  event.error != 0,
			}
		}
		consume(batch[:count])
	}
	return ctx.Err()
}

func (r *Reader) Close() {
	C.nd_pid_ring_close(r.handle)
	r.handle = nil
}
