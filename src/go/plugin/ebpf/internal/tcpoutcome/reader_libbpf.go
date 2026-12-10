// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package tcpoutcome

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle *C.struct_nd_tcp_reader
}

// Open attaches the complete observer or releases all acquired resources.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("TCP outcomes: %w", err)
	}
	var handle *C.struct_nd_tcp_reader
	var operation *C.char
	if status := C.nd_tcp_open(&handle, &operation); status != 0 {
		return nil, fmt.Errorf("TCP outcomes: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &reader{handle: handle}, nil
}

func (r *reader) Snapshot() (Counters, error) {
	if r.handle == nil {
		return Counters{}, errors.New("TCP outcome reader is closed")
	}

	var counts [C.ND_TCP_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_tcp_read(r.handle, &counts[0], &failedKey); status != 0 {
		return Counters{}, fmt.Errorf("read TCP outcome counter %d: %w", failedKey, syscall.Errno(-status))
	}
	return Counters{
		Started:         uint64(counts[C.ND_TCP_STARTED]),
		Established:     uint64(counts[C.ND_TCP_ESTABLISHED]),
		Refused:         uint64(counts[C.ND_TCP_REFUSED]),
		TimedOut:        uint64(counts[C.ND_TCP_TIMED_OUT]),
		Unreachable:     uint64(counts[C.ND_TCP_UNREACHABLE]),
		LocalError:      uint64(counts[C.ND_TCP_LOCAL_ERROR]),
		ClosedPending:   uint64(counts[C.ND_TCP_CLOSED_PENDING]),
		OtherError:      uint64(counts[C.ND_TCP_OTHER_ERROR]),
		UnknownOutcomes: uint64(counts[C.ND_TCP_UNKNOWN]),
	}, nil
}

func (r *reader) Close() {
	C.nd_tcp_close(r.handle)
	r.handle = nil
}
