//go:build linux && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

// Package dnsshm publishes DNS v2 snapshots for the installed network viewer.
package dnsshm

/*
#include "dns_shm_v2.h"
*/
import "C"

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/posixshm"
)

const maxRows = C.NETDATA_EBPFGO_DNS_FLOW_RING_CAP

type Writer struct {
	mu          sync.Mutex
	native      *posixshm.Writer
	updateEvery uint32
	rows        []C.struct_ebpfgo_dns_flow_record
}

func Open(updateEvery int) (*Writer, error) {
	return openNamed(updateEvery, C.NETDATA_EBPFGO_DNS_SHM_NAME, C.NETDATA_EBPFGO_DNS_SEM_NAME)
}

func openNamed(updateEvery int, shm, sem string) (*Writer, error) {
	if updateEvery < 1 || updateEvery > 20 {
		return nil, fmt.Errorf("DNS v2 SHM update_every must be in [1, 20], got %d", updateEvery)
	}

	native, err := posixshm.Open(shm, sem, posixshm.Layout{
		RowSize: C.sizeof_struct_ebpfgo_dns_flow_record,
		MaxRows: maxRows,
	})
	if err != nil {
		return nil, fmt.Errorf("open DNS v2 SHM: %w", err)
	}
	return &Writer{native: native, updateEvery: uint32(updateEvery)}, nil
}

// Publish replaces the complete snapshot. An empty snapshot signals a live
// producer with no recent completed flows.
func (w *Writer) Publish(flows []dns.Flow) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native == nil {
		return fmt.Errorf("DNS v2 SHM publisher is closed")
	}
	if len(flows) > maxRows {
		return fmt.Errorf("DNS v2 SHM holds %d rows, got %d", maxRows, len(flows))
	}

	w.rows = slices.Grow(w.rows[:0], len(flows))[:len(flows)]
	for i, flow := range flows {
		row := C.struct_ebpfgo_dns_flow_record{
			timestamp_us: C.uint64_t(flow.TimestampUsec),
			latency_us:   C.uint64_t(flow.LatencyUsec),
			client_port:  C.uint16_t(flow.ClientPort),
			query_type:   C.uint16_t(flow.QueryType),
			rcode:        C.uint16_t(flow.RCode),
			protocol:     C.uint8_t(flow.Protocol),
			ip_version:   C.uint8_t(flow.IPVersion),
		}
		if flow.TimedOut {
			row.timed_out = 1
		}
		// Copy the address bytes directly. inet_ntop reads these words in
		// network byte order, unlike the scalar ports and DNS codes.
		ipSize := len(flow.ServerIP)
		if flow.IPVersion == 4 {
			ipSize = 4
		}
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&row.server_ip[0])), ipSize), flow.ServerIP[:ipSize])
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&row.client_ip[0])), ipSize), flow.ClientIP[:ipSize])
		domain, _, _ := strings.Cut(flow.Domain, "\x00")
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&row.domain[0])), len(row.domain)-1), domain)
		w.rows[i] = row
	}

	wire := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(w.rows))), len(w.rows)*C.sizeof_struct_ebpfgo_dns_flow_record)
	if err := w.native.Publish(wire, 0, w.updateEvery); err != nil {
		return fmt.Errorf("publish DNS v2 SHM: %w", err)
	}
	return nil
}

func (w *Writer) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native != nil {
		w.native.Close()
		w.native = nil
		w.rows = nil
	}
}
