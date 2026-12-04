// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package vfs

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
	handle     *C.struct_nd_vfs_reader
	witnessErr error
	fsyncErr   error
}

var errClosed = errors.New("vfs reader is closed")

var operations = [OperationCount]int{
	Read:     C.ND_VFS_READ,
	Write:    C.ND_VFS_WRITE,
	OpenFile: C.ND_VFS_OPEN,
	Create:   C.ND_VFS_CREATE,
	Unlink:   C.ND_VFS_UNLINK,
	Fsync:    C.ND_VFS_FSYNC,
}

// Open attaches host-only native VFS completion probes.
func Open() (Reader, error) {
	r, err := open(false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// OpenScoped adds issuer and cgroup observations and attempts to enable proc witnesses.
func OpenScoped() (ScopedReader, error) {
	r, err := open(true)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func open(scoped bool) (*reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}
	var operation *C.char
	var fsyncErr error
	if status := C.nd_vfs_check_sync(&operation); status != 0 {
		fsyncErr = fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(-status))
	}

	r, failure, err := openWithWitness(scoped, fsyncErr)
	if err == nil || fsyncErr != nil || failure != C.ND_VFS_OPEN_PROGRAM_LOAD {
		return r, err
	}

	// libbpf loads the selected programs together. If opening works only
	// with the sync program disabled, keep the other operations available.
	r, _, fallbackErr := openWithWitness(scoped, err)
	if fallbackErr == nil {
		return r, nil
	}
	return nil, err
}

func openWithWitness(scoped bool, fsyncErr error) (*reader, C.enum_nd_vfs_open_failure, error) {
	r, failure, witnessErr := attach(scoped, scoped, fsyncErr)
	if !scoped || witnessErr == nil || failure == C.ND_VFS_OPEN_SHARED {
		return r, failure, witnessErr
	}
	r, failure, err := attach(scoped, false, fsyncErr)
	if err != nil {
		return nil, failure, err
	}
	r.witnessErr = witnessErr
	return r, failure, nil
}

func attach(scoped, witness bool, fsyncErr error) (*reader, C.enum_nd_vfs_open_failure, error) {
	r := reader{fsyncErr: fsyncErr}
	var operation, target *C.char
	var fsyncAttachError C.int
	var failure C.enum_nd_vfs_open_failure
	status := C.nd_vfs_open(&r.handle, C.bool(scoped), C.bool(witness), C.bool(fsyncErr == nil),
		&operation, &target, &fsyncAttachError, &failure)
	if status != 0 {
		err := syscall.Errno(-status)
		if target != nil {
			return nil, failure, fmt.Errorf("vfs: %s (%s): %w", C.GoString(operation), C.GoString(target), err)
		}
		return nil, failure, fmt.Errorf("vfs: %s: %w", C.GoString(operation), err)
	}
	if fsyncAttachError != 0 {
		r.fsyncErr = fmt.Errorf("attach vfs_fsync_range: %w", syscall.Errno(-fsyncAttachError))
	}
	return &r, failure, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errClosed
	}
	var raw [C.ND_VFS_OPERATIONS]C.struct_nd_vfs_counts
	var failedKey C.uint32_t
	if status := C.nd_vfs_read(r.handle, &raw[0], &failedKey); status != 0 {
		return Snapshot{}, fmt.Errorf("read vfs_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	snapshot := Snapshot{
		ReadBytes:  uint64(raw[C.ND_VFS_READ].bytes),
		WriteBytes: uint64(raw[C.ND_VFS_WRITE].bytes),
	}
	for operation, key := range operations {
		snapshot.Calls[operation] = uint64(raw[key].calls)
		snapshot.Errors[operation] = uint64(raw[key].errors)
	}
	return snapshot, nil
}

func (r *reader) FsyncError() error { return r.fsyncErr }

func (r *reader) Close() {
	C.nd_vfs_close(r.handle)
	r.handle = nil
}

func (r *reader) Drain() (process.Batch, error) {
	if r.handle == nil {
		return process.Batch{}, errClosed
	}
	var raw C.struct_nd_scope_batch
	count := C.nd_vfs_drain(r.handle, &raw)
	if count < 0 {
		return process.Batch{}, fmt.Errorf("drain scoped vfs events: %w", syscall.Errno(-count))
	}
	return process.DecodeScopeBatch(unsafe.Pointer(&raw), int(count)), nil
}

func (r *reader) SetWitnessReader(reader process.ProcReader) error {
	if r.handle == nil {
		return errClosed
	}
	if (reader.PIDNamespace == 0) != (reader.TID == 0) {
		return errors.New("vfs witness requires both a PID namespace and a TID")
	}
	if reader.TID != 0 && r.witnessErr != nil {
		return fmt.Errorf("%w: proc witness unavailable: %w", errors.ErrUnsupported, r.witnessErr)
	}
	status := C.nd_vfs_set_witness_reader(r.handle, C.uint32_t(reader.PIDNamespace), C.uint32_t(reader.TID))
	if status != 0 {
		return fmt.Errorf("set proc witness reader: %w", syscall.Errno(-status))
	}
	return nil
}
