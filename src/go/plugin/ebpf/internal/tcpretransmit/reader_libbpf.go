// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package tcpretransmit

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

type reader struct {
	handle *C.struct_nd_rt_reader
	from   time.Time
}

func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("TCP retransmissions: %w", err)
	}
	var handle *C.struct_nd_rt_reader
	var operation *C.char
	if status := C.nd_rt_open(&handle, &operation); status != 0 {
		return nil, fmt.Errorf("TCP retransmissions: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	from := time.Now()
	if status := C.nd_rt_activate(handle); status != 0 {
		C.nd_rt_close(handle)
		return nil, fmt.Errorf("activate TCP retransmission observation: %w", syscall.Errno(-status))
	}
	return &reader{handle: handle, from: from}, nil
}

func (r *reader) Close() {
	C.nd_rt_close(r.handle)
	r.handle = nil
}

var errClosed = errors.New("TCP retransmission reader is closed")

func (r *reader) Snapshot() (Counters, error) {
	if r.handle == nil {
		return Counters{}, errClosed
	}
	var counts [C.ND_RT_COUNTERS]C.uint64_t
	var key C.uint32_t
	if rc := C.nd_rt_read(r.handle, &counts[0], &key); rc != 0 {
		return Counters{}, fmt.Errorf("read TCP retransmission counter %d: %w", key, syscall.Errno(-rc))
	}
	return Counters{
		Grouped:      uint64(counts[C.ND_RT_GROUPED]),
		Unattributed: uint64(counts[C.ND_RT_UNATTRIBUTED]),
		Untracked:    uint64(counts[C.ND_RT_UNTRACKED]),
	}, nil
}

func (r *reader) Recent(ctx context.Context) (Interval, error) {
	if r.handle == nil {
		return Interval{}, errClosed
	}
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}

	start := time.Now()
	var uncertain C.int
	if rc := C.nd_rt_rotate(r.handle, &uncertain); rc != 0 {
		err := fmt.Errorf("rotate TCP retransmission maps: %w", syscall.Errno(-rc))
		if uncertain != 0 {
			return Interval{}, errors.Join(ErrUnrecoverable, err)
		}
		return Interval{}, errors.Join(ErrBeforeSwitch, err)
	}

	// Rotation succeeded. Even if we cannot publish, the next generation
	// starts here. No subsequent poll consumes an earlier partial batch.
	sample := Interval{From: r.from, Through: start, ScanStart: start}
	r.from = start
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}
	var batch *C.struct_nd_rt_batch
	if rc := C.nd_rt_drain(r.handle, &batch); rc != 0 {
		return Interval{}, fmt.Errorf("drain TCP retransmission maps: %w", syscall.Errno(-rc))
	}
	sample.ScanEnd = time.Now()
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}
	if batch.count < 1 || batch.count > C.ND_RT_SLOTS {
		return Interval{}, errors.New("invalid retransmission batch size")
	}

	sample.Groups = make([]Group, 0, int(batch.count)-1)
	for i := range int(batch.count) {
		key, value := &batch.keys[i], &batch.values[i]
		var ip [16]byte
		for j, b := range key.address {
			ip[j] = byte(b)
		}
		var addr netip.Addr
		switch key.family {
		case 0:
			sample.Unattributed = uint64(value.count)
			continue
		case unix.AF_INET:
			addr = netip.AddrFrom4([4]byte(ip[:4]))
		case unix.AF_INET6:
			addr = netip.AddrFrom16(ip)
		default:
			return Interval{}, errors.New("unknown TCP retransmission address family")
		}
		sample.Groups = append(sample.Groups, Group{
			Key: Key{
				CgroupID: uint64(key.cgroup), NetNS: uint64(key.netns),
				Address: addr, Port: uint16(key.port), Scope: uint32(key.scope),
			},
			Workload: C.GoString(&value.workload[0]), Count: uint64(value.count),
		})
	}
	if len(sample.Groups) != int(batch.count)-1 {
		return Interval{}, errors.New("missing retransmission overflow slot")
	}
	return sample, nil
}
