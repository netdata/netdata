// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package swap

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
	handle     *C.struct_nd_swap_reader
	witnessErr error
	cgroupErr  error
}

// Open attaches host-only swap probes.
func Open() (Reader, error) {
	r, err := open(false, false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// OpenScoped also records each call's issuer and owner and attempts to enable proc witnesses.
func OpenScoped() (ScopedReader, error) {
	r, witnessErr := open(true, true)
	if witnessErr == nil {
		return r, nil
	}

	r, err := open(true, false)
	if err != nil {
		return nil, err
	}
	r.witnessErr = witnessErr
	return r, nil
}

func open(scoped, witness bool) (*reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}
	var r reader
	var operation, cgroupUnavailable *C.char
	status := C.nd_swap_open(&r.handle, C.bool(scoped), C.bool(witness), &operation, &cgroupUnavailable)
	if status != 0 {
		return nil, fmt.Errorf("swap: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	if cgroupUnavailable != nil {
		r.cgroupErr = fmt.Errorf("%w: %s", errors.ErrUnsupported, C.GoString(cgroupUnavailable))
	}
	return &r, nil
}

var errClosed = errors.New("swap reader is closed")

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errClosed
	}
	var counts [C.ND_SWAP_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_swap_read(r.handle, &counts[0], &failedKey); status != 0 {
		return Snapshot{}, fmt.Errorf("read swap_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	return Snapshot{
		ReadCalls:  uint64(counts[C.ND_SWAP_READ]),
		WriteCalls: uint64(counts[C.ND_SWAP_WRITE]),
	}, nil
}

func (r *reader) Close() {
	C.nd_swap_close(r.handle)
	r.handle = nil
}

func (r *reader) Drain() (process.Batch, error) {
	if r.handle == nil {
		return process.Batch{}, errClosed
	}
	var raw C.struct_nd_scope_batch
	count := C.nd_swap_drain(r.handle, &raw)
	if count < 0 {
		return process.Batch{}, fmt.Errorf("drain scoped swap events: %w", syscall.Errno(-count))
	}
	return process.DecodeScopeBatch(unsafe.Pointer(&raw), int(count)), nil
}

func (r *reader) SetWitnessReader(reader process.ProcReader) error {
	if r.handle == nil {
		return errClosed
	}
	if (reader.PIDNamespace == 0) != (reader.TID == 0) {
		return errors.New("swap witness requires both a PID namespace and a TID")
	}
	if reader.TID != 0 && r.witnessErr != nil {
		return fmt.Errorf("%w: proc witness unavailable: %w", errors.ErrUnsupported, r.witnessErr)
	}
	status := C.nd_swap_set_witness_reader(r.handle, C.uint32_t(reader.PIDNamespace), C.uint32_t(reader.TID))
	if status != 0 {
		return fmt.Errorf("set proc witness reader: %w", syscall.Errno(-status))
	}
	return nil
}

func (r *reader) CgroupAttribution() error {
	if r.handle == nil {
		return errClosed
	}
	return r.cgroupErr
}
