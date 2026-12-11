// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package tcpaccept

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
	handle *C.struct_nd_accept_reader
	from   time.Time
}

func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("TCP accept overflows: %w", err)
	}
	var handle *C.struct_nd_accept_reader
	var operation *C.char
	if status := C.nd_accept_open(&handle, &operation); status != 0 {
		return nil, fmt.Errorf("TCP accept overflows: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	from := time.Now()
	if status := C.nd_accept_activate(handle); status != 0 {
		C.nd_accept_close(handle)
		return nil, fmt.Errorf("activate TCP accept overflow observation: %w", syscall.Errno(-status))
	}
	return &reader{handle: handle, from: from}, nil
}

func (r *reader) Close() {
	C.nd_accept_close(r.handle)
	r.handle = nil
}

var errClosed = errors.New("TCP accept overflow reader is closed")

func (r *reader) Snapshot() (Counters, error) {
	if r.handle == nil {
		return Counters{}, errClosed
	}
	var counts [C.ND_ACCEPT_COUNTERS]C.uint64_t
	var key C.uint32_t
	if rc := C.nd_accept_read(r.handle, &counts[0], &key); rc != 0 {
		return Counters{}, fmt.Errorf("read TCP accept overflow counter %d: %w", key, syscall.Errno(-rc))
	}
	return Counters{
		Grouped:      uint64(counts[C.ND_ACCEPT_GROUPED]),
		Unattributed: uint64(counts[C.ND_ACCEPT_UNATTRIBUTED]),
		Errors:       uint64(counts[C.ND_ACCEPT_ERRORS]),
	}, nil
}

func (r *reader) rotate() error {
	var uncertain C.int
	if rc := C.nd_accept_rotate(r.handle, &uncertain); rc != 0 {
		err := fmt.Errorf("rotate TCP accept overflow maps: %w", syscall.Errno(-rc))
		if uncertain != 0 {
			r.from = time.Time{}
			return errors.Join(ErrUncertain, err)
		}
		return errors.Join(ErrBeforeSwitch, err)
	}
	return nil
}

func (r *reader) Recent(ctx context.Context) (Interval, error) {
	if r.handle == nil {
		return Interval{}, errClosed
	}
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}

	if r.from.IsZero() {
		// The failed switch left two possible writer maps. Retry the same
		// update before touching either. Success waits for prior writers,
		// even if this was already the active map. The regular rotation
		// below discards the other map before giving it to new writers.
		if err := r.rotate(); err != nil {
			return Interval{}, err
		}
		if err := ctx.Err(); err != nil {
			return Interval{}, err
		}
	}

	start := time.Now()
	if err := r.rotate(); err != nil {
		return Interval{}, err
	}

	// Rotation succeeded. Even if we cannot publish, the next generation
	// starts here. No subsequent poll consumes an earlier partial batch.
	sample := Interval{From: r.from, Through: start, ScanStart: start}
	r.from = start
	if sample.From.IsZero() {
		// Neither map had reliable bounds. Leave the sealed one dirty so
		// the next rotation discards it. Only the new interval is usable.
		return Interval{}, errors.New("resumed TCP accept overflow tracking after an uncertain interval")
	}
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}
	var batch *C.struct_nd_accept_batch
	if rc := C.nd_accept_drain(r.handle, &batch); rc != 0 {
		return Interval{}, fmt.Errorf("drain TCP accept overflow maps: %w", syscall.Errno(-rc))
	}
	sample.ScanEnd = time.Now()
	if err := ctx.Err(); err != nil {
		return Interval{}, err
	}
	if batch.count < 1 || batch.count > C.ND_ACCEPT_SLOTS {
		return Interval{}, errors.New("invalid accept overflow batch size")
	}

	sample.Groups = make([]Group, 0, int(batch.count)-1)
	for i := range int(batch.count) {
		key, value := &batch.keys[i], &batch.values[i]
		var ip [16]byte
		for j, b := range value.address {
			ip[j] = byte(b)
		}
		var addr netip.Addr
		switch value.family {
		case 0:
			sample.Unattributed = uint64(value.count)
			continue
		case unix.AF_INET:
			addr = netip.AddrFrom4([4]byte(ip[:4]))
		case unix.AF_INET6:
			addr = netip.AddrFrom16(ip)
		default:
			return Interval{}, errors.New("unknown TCP listener address family")
		}
		sample.Groups = append(sample.Groups, Group{
			Key: Key{
				NetNS: uint64(key.netns), Listener: uint64(key.listener),
			},
			CgroupID: uint64(value.cgroup), Address: addr, Port: uint16(value.port), Scope: uint32(value.scope),
			Workload: C.GoString(&value.workload[0]), Count: uint64(value.count),
		})
	}
	if len(sample.Groups) != int(batch.count)-1 {
		return Interval{}, errors.New("missing unattributed TCP accept overflow slot")
	}
	return sample, nil
}
