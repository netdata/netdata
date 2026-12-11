// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package disk

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

var errClosed = errors.New("disk latency reader is closed")

type reader struct {
	handle *C.struct_nd_disk_reader
}

var _ [latency.BucketCount]struct{} = [C.ND_LATENCY_BUCKET_COUNT]struct{}{}

// Open attaches both block request latency probes.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("disk latency: %w", err)
	}

	var operation *C.char
	r := &reader{}
	if status := C.nd_disk_open(&r.handle, &operation); status != 0 {
		return nil, fmt.Errorf("disk latency: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return r, nil
}

func (r *reader) Read(device Device) (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errClosed
	}
	var value C.struct_nd_disk_snapshot
	if status := C.nd_disk_read(r.handle, C.ulonglong(device.Sequence), &value); status != 0 {
		return Snapshot{}, fmt.Errorf("disk latency: read or enroll %d:%d (diskseq %d): %w",
			device.Major, device.Minor, device.Sequence, syscall.Errno(-status))
	}
	snapshot := Snapshot{
		SumNanoseconds: uint64(value.sum_nanoseconds),
		Dropped:        uint64(value.dropped),
	}
	for i := range snapshot.Buckets {
		snapshot.Buckets[i] = uint64(value.buckets[i])
	}
	return snapshot, nil
}

func (r *reader) Forget(device Device) error {
	if r.handle == nil {
		return errClosed
	}
	if status := C.nd_disk_forget(r.handle, C.ulonglong(device.Sequence)); status != 0 {
		return fmt.Errorf("disk latency: forget %d:%d (diskseq %d): %w",
			device.Major, device.Minor, device.Sequence, syscall.Errno(-status))
	}
	return nil
}

func (r *reader) Close() {
	C.nd_disk_close(r.handle)
	r.handle = nil
}
