// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package filesystem

/*
#include <stdlib.h>
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

var errClosed = errors.New("filesystem latency reader is closed")

type reader struct {
	handle *C.struct_nd_filesystem_reader
	links  map[string]*link
}

type link struct {
	handle *C.struct_nd_filesystem_link
	owner  *reader
	symbol string
}

var _ [latency.BucketCount]struct{} = [C.ND_LATENCY_BUCKET_COUNT]struct{}{}
var _ [Slots]struct{} = [C.ND_FILESYSTEM_SLOTS]struct{}{}

// Open allocates the job's cumulative histograms and checks tracing support.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("filesystem latency: %w", err)
	}

	var operation *C.char
	var handle *C.struct_nd_filesystem_reader
	if status := C.nd_filesystem_open(&handle, &operation); status != 0 {
		return nil, fmt.Errorf("filesystem latency: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &reader{
		handle: handle,
		links:  make(map[string]*link),
	}, nil
}

func (r *reader) Attach(symbol string, slot int) (Link, error) {
	if r.handle == nil {
		return nil, errClosed
	}
	if slot < 0 || slot >= Slots {
		return nil, fmt.Errorf("filesystem latency: histogram slot %d is out of range", slot)
	}
	if symbol == "" || strings.ContainsRune(symbol, 0) {
		return nil, errors.New("filesystem latency: invalid target symbol")
	}
	if r.links[symbol] != nil {
		return nil, fmt.Errorf("filesystem latency: target %q is already attached", symbol)
	}

	target := C.CString(symbol)
	defer C.free(unsafe.Pointer(target))

	var handle *C.struct_nd_filesystem_link
	var unavailable C.bool
	var operation *C.char
	if status := C.nd_filesystem_attach(r.handle, target, C.uint(slot), &handle, &unavailable, &operation); status != 0 {
		err := fmt.Errorf("filesystem latency: %s for %q: %w", C.GoString(operation), symbol, syscall.Errno(-status))
		if unavailable {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		return nil, err
	}
	l := &link{
		handle: handle,
		owner:  r,
		symbol: symbol,
	}
	r.links[symbol] = l
	return l, nil
}

func (r *reader) Read(slot int) (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errClosed
	}
	if slot < 0 || slot >= Slots {
		return Snapshot{}, fmt.Errorf("filesystem latency: histogram slot %d is out of range", slot)
	}

	var value C.struct_nd_filesystem_snapshot
	if status := C.nd_filesystem_read(r.handle, C.uint(slot), &value); status != 0 {
		return Snapshot{}, fmt.Errorf("filesystem latency: read histogram slot %d: %w", slot, syscall.Errno(-status))
	}
	snapshot := Snapshot{SumNanoseconds: uint64(value.sum_nanoseconds)}
	for i := range snapshot.Buckets {
		snapshot.Buckets[i] = uint64(value.buckets[i])
	}
	return snapshot, nil
}

func (l *link) Close() {
	if l.handle == nil {
		return
	}
	C.nd_filesystem_detach(l.handle)
	delete(l.owner.links, l.symbol)
	l.handle = nil
	l.owner = nil
}

func (r *reader) Close() {
	for _, l := range r.links {
		l.Close()
	}
	C.nd_filesystem_close(r.handle)
	r.handle = nil
}
