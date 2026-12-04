// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package oomkill

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

type reader struct {
	handle     *C.struct_nd_oomkill_reader
	witnessErr error
}

var errClosed = errors.New("OOM victim reader is closed")

// Open attaches the host-only OOM victim probe.
func Open() (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}
	r, _, err := open(false, false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// OpenScoped adds victim and cgroup observations and attempts to enable proc witnesses.
func OpenScoped() (ScopedReader, error) {
	var operation *C.char
	if status := C.nd_oomkill_validate_scoped_target(&operation); status != 0 {
		return nil, fmt.Errorf("oomkill: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	r, retryWithoutWitness, witnessErr := open(true, true)
	if witnessErr == nil {
		return r, nil
	}
	if !retryWithoutWitness {
		return nil, witnessErr
	}

	r, _, err := open(true, false)
	if err != nil {
		return nil, err
	}
	r.witnessErr = witnessErr
	return r, nil
}

func open(scoped, witness bool) (*reader, bool, error) {
	var r reader
	var operation *C.char
	var retryWithoutWitness C.bool
	status := C.nd_oomkill_open(&r.handle, C.bool(scoped), C.bool(witness), &operation, &retryWithoutWitness)
	if status != 0 {
		err := fmt.Errorf("oomkill: %s: %w", C.GoString(operation), syscall.Errno(-status))
		return nil, bool(retryWithoutWitness), err
	}
	return &r, false, nil
}

func (r *reader) Read() (uint64, error) {
	if r.handle == nil {
		return 0, errClosed
	}
	var total C.uint64_t
	if status := C.nd_oomkill_read(r.handle, &total); status != 0 {
		return 0, fmt.Errorf("read oomkill_counts: %w", syscall.Errno(-status))
	}
	return uint64(total), nil
}

func (r *reader) Close() {
	C.nd_oomkill_close(r.handle)
	r.handle = nil
}

func (r *reader) Drain() (process.Batch, error) {
	if r.handle == nil {
		return process.Batch{}, errClosed
	}
	var raw C.struct_nd_scope_batch
	count := C.nd_oomkill_drain(r.handle, &raw)
	if count < 0 {
		return process.Batch{}, fmt.Errorf("drain scoped OOM victim events: %w", syscall.Errno(-count))
	}
	return process.DecodeScopeBatch(unsafe.Pointer(&raw), int(count)), nil
}

func (r *reader) SetWitnessReader(reader process.ProcReader) error {
	if r.handle == nil {
		return errClosed
	}
	if (reader.PIDNamespace == 0) != (reader.TID == 0) {
		return errors.New("OOM victim witness requires both a PID namespace and a TID")
	}
	if reader.TID != 0 && r.witnessErr != nil {
		return fmt.Errorf("%w: proc witness unavailable: %w", errors.ErrUnsupported, r.witnessErr)
	}
	status := C.nd_oomkill_set_witness_reader(r.handle, C.uint32_t(reader.PIDNamespace), C.uint32_t(reader.TID))
	if status != 0 {
		return fmt.Errorf("set proc witness reader: %w", syscall.Errno(-status))
	}
	return nil
}
