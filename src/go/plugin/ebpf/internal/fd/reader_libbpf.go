// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package fd

/*
#include <stdlib.h>
#include "../pidmap/layout.h"
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
)

type reader struct {
	handle *C.struct_nd_fd_reader
}

type pidReader struct {
	*pidring.Reader
	*reader
}

type pidMapReader struct {
	*pidmap.Reader[Snapshot]
	*reader
}

// Open attaches the file descriptor probes.
func Open(collectPIDs bool) (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("fd: %w", err)
	}

	symbols, err := os.Open("/proc/kallsyms")
	if err != nil {
		return nil, fmt.Errorf("fd: open kernel symbols: %w", err)
	}
	defer symbols.Close()

	targets, err := resolveTargets(symbols, runtime.GOARCH)
	if err != nil {
		return nil, err
	}

	target := C.CString(targets.open)
	defer C.free(unsafe.Pointer(target))
	closeTarget := C.CString(targets.close)
	defer C.free(unsafe.Pointer(closeTarget))
	var compatTarget *C.char
	if targets.compatClose != "" {
		compatTarget = C.CString(targets.compatClose)
		defer C.free(unsafe.Pointer(compatTarget))
	}
	var handle *C.struct_nd_fd_reader
	var operation *C.char
	var eventsFD, countsFD C.int
	if status := C.nd_fd_open(&handle, target, closeTarget, compatTarget, C.bool(collectPIDs), &eventsFD, &countsFD, &operation); status != 0 {
		return nil, fmt.Errorf(
			"fd: %s (%s, %s): %w",
			C.GoString(operation),
			targets.open,
			targets.close,
			syscall.Errno(-status),
		)
	}
	r := &reader{handle: handle}
	if eventsFD >= 0 {
		events, err := pidring.Open(int(eventsFD), PIDClose)
		if err != nil {
			r.Close()
			return nil, fmt.Errorf("fd: %w", err)
		}
		return &pidReader{Reader: events, reader: r}, nil
	}
	if countsFD >= 0 {
		return &pidMapReader{Reader: pidmap.NewReader(int(countsFD), "fd_pid_counts", pidCounters), reader: r}, nil
	}
	return r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("fd reader is closed")
	}

	var snapshot C.struct_nd_fd_snapshot
	var key C.uint32_t
	if status := C.nd_fd_read(r.handle, &snapshot, &key); status != 0 {
		return Snapshot{}, fmt.Errorf("fd: read tbl_fd_global key %d: %w", key, syscall.Errno(-status))
	}

	return Snapshot{
		Open:        uint64(snapshot.counters[C.ND_FD_OPEN]),
		OpenErrors:  uint64(snapshot.counters[C.ND_FD_OPEN_ERRORS]),
		Close:       uint64(snapshot.counters[C.ND_FD_CLOSE]),
		CloseErrors: uint64(snapshot.counters[C.ND_FD_CLOSE_ERRORS]),
	}, nil
}

func (r *reader) Close() {
	C.nd_fd_close(r.handle)
	r.handle = nil
}

func (r *pidReader) Close() {
	r.Reader.Close()
	r.reader.Close()
}

func pidCounters(counts pidmap.Counters) Snapshot {
	return Snapshot{
		Open:        counts[C.ND_FD_PID_OPEN_OK] + counts[C.ND_FD_PID_OPEN_ERR],
		OpenErrors:  counts[C.ND_FD_PID_OPEN_ERR],
		Close:       counts[C.ND_FD_PID_CLOSE_OK] + counts[C.ND_FD_PID_CLOSE_ERR],
		CloseErrors: counts[C.ND_FD_PID_CLOSE_ERR],
	}
}

func (r *pidMapReader) Close() {
	r.Reader.Close()
	r.reader.Close()
}
