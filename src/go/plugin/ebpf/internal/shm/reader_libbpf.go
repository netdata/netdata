// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package shm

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
	handle     *C.struct_nd_shm_reader
	witnessErr error
}

var errClosed = errors.New("shm reader is closed")

// Open attaches host-only native SHM entry probes.
func Open() (Reader, error) {
	r, err := open(false, false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// OpenScoped adds issuer and cgroup observations and attempts to enable proc witnesses.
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
	var operation *C.char
	if status := C.nd_shm_open(&r.handle, C.bool(scoped), C.bool(witness), &operation); status != 0 {
		return nil, fmt.Errorf("shm: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errClosed
	}
	var counts [C.ND_SHM_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_shm_read(r.handle, &counts[0], &failedKey); status != 0 {
		return Snapshot{}, fmt.Errorf("read shm_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	return Snapshot{
		Get: uint64(counts[C.ND_SHM_GET]),
		At:  uint64(counts[C.ND_SHM_AT]),
		Dt:  uint64(counts[C.ND_SHM_DT]),
		Ctl: uint64(counts[C.ND_SHM_CTL]),
	}, nil
}

func (r *reader) Close() {
	C.nd_shm_close(r.handle)
	r.handle = nil
}

func (r *reader) ReadScopeLoss() (process.ScopeLoss, error) {
	if r.handle == nil {
		return process.ScopeLoss{}, errClosed
	}
	var loss C.struct_nd_scope_loss
	if status := C.nd_shm_read_scope_loss(r.handle, &loss); status != 0 {
		return process.ScopeLoss{}, fmt.Errorf("read scoped shm loss: %w", syscall.Errno(-status))
	}
	return process.ScopeLoss{Activity: uint64(loss.activity), AppIdentity: uint64(loss.app_identity)}, nil
}

func (r *reader) Drain() (process.Batch, error) {
	if r.handle == nil {
		return process.Batch{}, errClosed
	}
	var raw C.struct_nd_scope_batch
	count := C.nd_shm_drain(r.handle, &raw)
	if count < 0 {
		return process.Batch{}, fmt.Errorf("drain scoped shm events: %w", syscall.Errno(-count))
	}
	return process.DecodeScopeBatch(unsafe.Pointer(&raw), int(count)), nil
}

func (r *reader) SetWitnessReader(reader process.ProcReader) error {
	if r.handle == nil {
		return errClosed
	}
	if (reader.PIDNamespace == 0) != (reader.TID == 0) {
		return errors.New("shm witness requires both a PID namespace and a TID")
	}
	if reader.TID != 0 && r.witnessErr != nil {
		return fmt.Errorf("%w: proc witness unavailable: %w", errors.ErrUnsupported, r.witnessErr)
	}
	status := C.nd_shm_set_witness_reader(r.handle, C.uint32_t(reader.PIDNamespace), C.uint32_t(reader.TID))
	if status != 0 {
		return fmt.Errorf("set proc witness reader: %w", syscall.Errno(-status))
	}
	return nil
}
