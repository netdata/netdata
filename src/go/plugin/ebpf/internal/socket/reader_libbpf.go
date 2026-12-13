// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package socket

/*
#include "../pidmap/layout.h"
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
)

type reader struct {
	*pidmap.Reader[PIDSnapshot]
	handle *C.struct_nd_socket_reader
}

// Open attaches the per-process socket probes.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}

	var handle *C.struct_nd_socket_reader
	var operation, target *C.char
	var countsFD C.int
	if status := C.nd_socket_open(&handle, &countsFD, &operation, &target); status != 0 {
		if target != nil {
			return nil, fmt.Errorf(
				"socket: %s %s: %w",
				C.GoString(operation),
				C.GoString(target),
				syscall.Errno(-status),
			)
		}
		return nil, fmt.Errorf("socket: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &reader{
		Reader: pidmap.NewReader(int(countsFD), "socket_pid_counts", pidCounters),
		handle: handle,
	}, nil
}

func (r *reader) RefreshTargets() error {
	if r.handle == nil {
		return errors.New("socket reader is closed")
	}
	var target *C.char
	if status := C.nd_socket_refresh_targets(r.handle, &target); status != 0 {
		return fmt.Errorf("attach IPv6 probe %s: %w", C.GoString(target), syscall.Errno(-status))
	}
	return nil
}

func (r *reader) Close() {
	r.Reader.Close()
	C.nd_socket_close(r.handle)
	r.handle = nil
}

func pidCounters(counts pidmap.Counters) PIDSnapshot {
	return PIDSnapshot{
		BytesSent:      counts[C.ND_SOCKET_PID_BYTES_SENT],
		BytesReceived:  counts[C.ND_SOCKET_PID_BYTES_RECEIVED],
		TCPSent:        counts[C.ND_SOCKET_PID_TCP_SENT],
		TCPReceived:    counts[C.ND_SOCKET_PID_TCP_RECEIVED],
		UDPSent:        counts[C.ND_SOCKET_PID_UDP_SENT],
		UDPReceived:    counts[C.ND_SOCKET_PID_UDP_RECEIVED],
		TCPClose:       counts[C.ND_SOCKET_PID_TCP_CLOSE],
		TCPConnectIPv4: counts[C.ND_SOCKET_PID_TCP_CONNECT_IPV4],
		TCPConnectIPv6: counts[C.ND_SOCKET_PID_TCP_CONNECT_IPV6],
	}
}
