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
	"net/netip"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle     *C.struct_nd_tcp_reader
	bootOffset int64
}

// Open attaches the complete observer or releases all acquired resources.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("TCP outcomes: %w", err)
	}
	offset, err := bootTimeOffset()
	if err != nil {
		return nil, fmt.Errorf("TCP outcomes: determine host boot clock: %w", err)
	}
	var handle *C.struct_nd_tcp_reader
	var operation *C.char
	if status := C.nd_tcp_open(&handle, &operation); status != 0 {
		return nil, fmt.Errorf("TCP outcomes: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &reader{handle: handle, bootOffset: offset}, nil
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
		OmittedDetails:  uint64(counts[C.ND_TCP_OMITTED]),
	}, nil
}

func (r *reader) Close() {
	C.nd_tcp_close(r.handle)
	r.handle = nil
}

var failureNames = [...]string{
	C.ND_TCP_REFUSED:        "refused",
	C.ND_TCP_TIMED_OUT:      "timed_out",
	C.ND_TCP_UNREACHABLE:    "unreachable",
	C.ND_TCP_LOCAL_ERROR:    "local_error",
	C.ND_TCP_CLOSED_PENDING: "closed_pending",
	C.ND_TCP_OTHER_ERROR:    "other_error",
}

// BPF timestamps use the host clock. Linux exposes offsets for the time
// namespace of children, which must match the clock used by this process.
func bootTimeOffset() (int64, error) {
	active, err := os.Stat("/proc/self/ns/time")
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // Kernel without time namespaces.
	}
	if err != nil {
		return 0, err
	}
	children, err := os.Stat("/proc/self/ns/time_for_children")
	if err != nil {
		return 0, err
	}
	if !os.SameFile(active, children) {
		return 0, errors.New("active and child time namespaces differ")
	}
	data, err := os.ReadFile("/proc/self/timens_offsets")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		var clock string
		var sec, nsec int64
		if n, _ := fmt.Sscan(line, &clock, &sec, &nsec); n == 3 && clock == "boottime" && nsec >= 0 && nsec < 1e9 {
			return sec*1e9 + nsec, nil
		}
	}
	return 0, errors.New("missing or invalid boot time offset")
}

func bootTime() (int64, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0, err
	}
	return now.Nano(), nil
}

func (r *reader) Recent() (*View, error) {
	if r.handle == nil {
		return nil, errors.New("TCP outcome reader is closed")
	}
	const period = int64(C.ND_TCP_PERIOD_NS)
	// A batch can straddle a retention boundary. Retry once with the new
	// epoch. Never hand the previous window to a caller after expiry.
	for range 2 {
		start, err := bootTime()
		if err != nil {
			return nil, err
		}
		epoch := (start - r.bootOffset) / period
		var sample C.struct_nd_tcp_sample
		code := C.nd_tcp_recent(r.handle, C.uint64_t(epoch), &sample)
		if code == -C.int(syscall.EAGAIN) {
			continue
		}
		if code != 0 {
			return nil, fmt.Errorf("read TCP failure aggregates: %w", syscall.Errno(-code))
		}
		end, err := bootTime()
		if err != nil {
			return nil, err
		}
		if (end-r.bootOffset)/period != epoch {
			continue
		}
		wall := time.Now().Round(0)
		hostEnd := end - r.bootOffset
		at := func(ns int64) time.Time { return wall.Add(time.Duration(ns - hostEnd)) }
		view := &View{
			elapsed: func() (time.Duration, error) {
				now, err := bootTime()
				return time.Duration(now - end), err
			},
			From:            at(max(int64(sample.started)-r.bootOffset, (epoch-1)*period)),
			ScanStart:       at(start - r.bootOffset),
			Through:         wall,
			Expires:         at((epoch + 1) * period),
			Pending:         uint64(sample.pending),
			UnknownOutcomes: uint64(sample.unknown),
			OmittedDetails:  uint64(sample.omitted),
		}
		rows := make([]Row, 0, int(sample.count))
		for _, item := range unsafe.Slice(sample.rows, int(sample.count)) {
			key, detail := item.key, item.detail
			var ip [16]byte
			for i, b := range key.address {
				ip[i] = byte(b)
			}
			addr := netip.AddrFrom16(ip)
			if key.family == unix.AF_INET {
				addr = netip.AddrFrom4([4]byte(ip[:4]))
			}
			if int(key.outcome) >= len(failureNames) || failureNames[key.outcome] == "" || (key.family != unix.AF_INET && key.family != unix.AF_INET6) {
				return nil, errors.New("unexpected TCP failure map value")
			}
			rows = append(rows, Row{
				CgroupID: uint64(key.cgroup), NetNS: uint32(key.netns),
				Workload: C.GoString(&detail.workload[0]), Address: addr, Port: uint16(key.port),
				Outcome: failureNames[key.outcome], Count: uint64(detail.count),
				First: at(int64(detail.first)), Last: at(int64(detail.last)),
			})
		}
		view.Rows = mergeRows(rows)
		return view, nil
	}
	return nil, errors.New("TCP retention boundary changed during read")
}
