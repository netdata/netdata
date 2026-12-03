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
	handle *C.struct_nd_socket_reader
}

type pidMapReader struct {
	*pidmap.Reader[PIDSnapshot]
	*reader
}

// Open attaches the socket probes and optionally enables the per-process map.
func Open(collectPIDs bool) (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}

	var handle *C.struct_nd_socket_reader
	var operation, target *C.char
	var countsFD C.int
	if status := C.nd_socket_open(&handle, C.bool(collectPIDs), &countsFD, &operation, &target); status != 0 {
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
	r := &reader{handle: handle}
	if countsFD >= 0 {
		return &pidMapReader{Reader: pidmap.NewReader(int(countsFD), "socket_pid_counts", pidCounters), reader: r}, nil
	}
	return r, nil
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

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("socket reader is closed")
	}

	var snapshot C.struct_nd_socket_snapshot
	var key C.uint32_t
	if status := C.nd_socket_read(r.handle, &snapshot, &key); status != 0 {
		return Snapshot{}, fmt.Errorf("socket: read tbl_socket_host key %d: %w", key, syscall.Errno(-status))
	}

	return Snapshot{
		TCPReceived:    uint64(snapshot.counters[C.ND_SOCKET_TCP_RECEIVED]),
		TCPSent:        uint64(snapshot.counters[C.ND_SOCKET_TCP_SENT]),
		TCPErrors:      uint64(snapshot.counters[C.ND_SOCKET_TCP_ERRORS]),
		TCPClose:       uint64(snapshot.counters[C.ND_SOCKET_TCP_CLOSE]),
		TCPRetransmits: uint64(snapshot.counters[C.ND_SOCKET_TCP_RETRANSMITS]),
		TCPConnectIPv4: uint64(snapshot.counters[C.ND_SOCKET_TCP_CONNECT_IPV4]),
		TCPConnectIPv6: uint64(snapshot.counters[C.ND_SOCKET_TCP_CONNECT_IPV6]),
		TCPAccepted:    uint64(snapshot.counters[C.ND_SOCKET_TCP_ACCEPTED]),
		UDPReceived:    uint64(snapshot.counters[C.ND_SOCKET_UDP_RECEIVED]),
		UDPSent:        uint64(snapshot.counters[C.ND_SOCKET_UDP_SENT]),
		UDPAccepted:    uint64(snapshot.counters[C.ND_SOCKET_UDP_ACCEPTED]),
	}, nil
}

func (r *reader) Close() {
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

func (r *pidMapReader) Close() {
	r.Reader.Close()
	r.reader.Close()
}
