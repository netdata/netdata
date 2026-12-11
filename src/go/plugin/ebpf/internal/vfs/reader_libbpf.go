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
	return decodeSnapshot(&raw), nil
}

func decodeSnapshot(raw *[C.ND_VFS_OPERATIONS]C.struct_nd_vfs_counts) Snapshot {
	snapshot := Snapshot{
		ReadBytes:  uint64(raw[C.ND_VFS_READ].bytes),
		WriteBytes: uint64(raw[C.ND_VFS_WRITE].bytes),
	}
	for operation, key := range operations {
		snapshot.Calls[operation] = uint64(raw[key].calls)
		snapshot.Errors[operation] = uint64(raw[key].errors)
	}
	return snapshot
}

func (r *reader) FsyncError() error { return r.fsyncErr }

func (r *reader) Close() {
	C.nd_vfs_close(r.handle)
	r.handle = nil
}

func (r *reader) Drain() (WitnessBatch, error) {
	if r.handle == nil {
		return WitnessBatch{}, errClosed
	}
	var raw C.struct_nd_vfs_witness_batch
	count := C.nd_vfs_drain(r.handle, &raw)
	if count < 0 {
		return WitnessBatch{}, fmt.Errorf("drain vfs witnesses: %w", syscall.Errno(-count))
	}
	batch := WitnessBatch{Batch: process.Batch{
		WitnessLoss: uint64(raw.loss),
		Produced:    uint64(raw.produced),
		Consumed:    uint64(raw.consumed),
		More:        raw.consumed != raw.produced,
	}}
	if count != 0 {
		batch.Witnesses = make([]Witness, count)
	}
	for i, record := range unsafe.Slice(raw.records, int(count)) {
		batch.Witnesses[i] = Witness{
			Event: process.Event{
				Kind:   process.ProcWitness,
				TimeNS: uint64(record.event.time_ns),
				Process: process.ProcessIdentity{
					TGID:        uint32(record.event.tgid),
					StartBootNS: uint64(record.event.group_birth_ns),
				},
				ImageID: uint64(record.event.image_id),
				Reader: process.ProcReader{
					PIDNamespace: uint32(record.event.reader_pidns),
					TID:          uint32(record.event.reader_tid),
				},
				SubjectPID: uint32(record.event.subject_pid),
			},
			CountsValid: record.counts_valid != 0,
		}
		if batch.Witnesses[i].CountsValid {
			batch.Witnesses[i].Counts = decodeSnapshot(&record.operations)
		}
	}
	return batch, nil
}

func (r *reader) ReadApps() ([]AppCounter, error) {
	if r.handle == nil {
		return nil, errClosed
	}
	var key C.struct_nd_vfs_image
	var previous *C.struct_nd_vfs_image
	var raw [C.ND_VFS_READ_BATCH]C.struct_nd_vfs_app_sample
	var result []AppCounter
	for {
		count := int(C.nd_vfs_read_apps(r.handle, previous, &raw[0]))
		if count < 0 {
			return nil, fmt.Errorf("read vfs_app_counts: %w", syscall.Errno(-count))
		}
		result = appendAppSamples(result, raw[:count])
		if count < len(raw) {
			return result, nil
		}
		key = raw[count-1].key
		previous = &key
	}
}

func appendAppSamples(result []AppCounter, raw []C.struct_nd_vfs_app_sample) []AppCounter {
	for i := range raw {
		row := &raw[i]
		result = append(result, AppCounter{
			Process:     process.ProcessIdentity{TGID: uint32(row.key.tgid), StartBootNS: uint64(row.key.group_birth_ns)},
			ImageID:     uint64(row.key.image_id),
			Counts:      decodeSnapshot(&row.sample.operations),
			CountsValid: bool(row.sample.valid),
			LastNS:      uint64(row.sample.last_ns),
			TerminalNS:  uint64(row.sample.terminal_ns),
		})
	}
	return result
}

func (r *reader) ReadTerminalApps() ([]AppCounter, error) {
	if r.handle == nil {
		return nil, errClosed
	}
	var bucket, next, matched C.uint32_t
	var previous *C.uint32_t
	var raw [C.ND_VFS_READ_BATCH]C.struct_nd_vfs_app_sample
	var result []AppCounter
	for {
		status := C.nd_vfs_terminal_apps(r.handle, previous, &next, &raw[0], &matched)
		if status < 0 {
			errno := syscall.Errno(-status)
			// HASH batch walks can return ENOSPC for a single crowded
			// bucket. Older kernels may only support single-key walks.
			if errno != syscall.ENOSPC && errno != syscall.EINVAL && errno != syscall.EOPNOTSUPP {
				return nil, fmt.Errorf("read terminal VFS images: %w", errno)
			}
			rows, err := r.ReadApps()
			if err != nil {
				return nil, err
			}
			result = result[:0]
			for _, row := range rows {
				if row.TerminalNS != 0 {
					result = append(result, row)
				}
			}
			return result, nil
		}
		result = appendAppSamples(result, raw[:matched])
		if status == 0 {
			return result, nil
		}
		bucket = next
		previous = &bucket
	}
}

func (r *reader) DeleteApp(id process.ProcessIdentity, generation uint64) error {
	if r.handle == nil {
		return errClosed
	}
	key := C.struct_nd_vfs_image{tgid: C.uint(id.TGID), group_birth_ns: C.ulonglong(id.StartBootNS), image_id: C.ulonglong(generation)}
	if status := C.nd_vfs_delete_app(r.handle, &key); status != 0 {
		return fmt.Errorf("retire VFS image %d/%d/%d: %w", id.TGID, id.StartBootNS, generation, syscall.Errno(-status))
	}
	return nil
}

func (r *reader) DeleteCgroup(id uint64) error {
	if r.handle == nil {
		return errClosed
	}
	if status := C.nd_vfs_delete_cgroup(r.handle, C.uint64_t(id)); status != 0 {
		return fmt.Errorf("retire VFS cgroup %d: %w", id, syscall.Errno(-status))
	}
	return nil
}

func (r *reader) ReadCgroups() ([]CgroupCounter, error) {
	if r.handle == nil {
		return nil, errClosed
	}
	var key C.uint64_t
	var previous *C.uint64_t
	var raw [C.ND_VFS_READ_BATCH]C.struct_nd_vfs_cgroup_sample
	var result []CgroupCounter
	for {
		count := int(C.nd_vfs_read_cgroups(r.handle, previous, &raw[0]))
		if count < 0 {
			return nil, fmt.Errorf("read vfs_cg_counts: %w", syscall.Errno(-count))
		}
		for i := range count {
			row := &raw[i]
			result = append(result, CgroupCounter{
				ID:          uint64(row.key),
				TerminalNS:  uint64(row.sample.terminal_ns),
				Counts:      decodeSnapshot(&row.sample.operations),
				CountsValid: bool(row.sample.valid),
			})
		}
		if count < len(raw) {
			return result, nil
		}
		key = raw[count-1].key
		previous = &key
	}
}

func (r *reader) ScopeFailures() (ScopeFailures, error) {
	if r.handle == nil {
		return ScopeFailures{}, errClosed
	}
	var raw [C.ND_VFS_SCOPE_COUNTERS]C.uint64_t
	var missed C.uint64_t
	if status := C.nd_vfs_read_failures(r.handle, &raw[0], &missed); status != 0 {
		return ScopeFailures{}, fmt.Errorf("read vfs_scope_loss: %w", syscall.Errno(-status))
	}
	return ScopeFailures{
		CgroupFailures:        uint64(raw[C.ND_VFS_CGROUP_INSERT_FAILURE]),
		AppFailures:           uint64(raw[C.ND_VFS_APP_INSERT_FAILURE]),
		UnstableApps:          uint64(raw[C.ND_VFS_UNSTABLE_APP]),
		ImageLifetimeFailures: uint64(raw[C.ND_VFS_IMAGE_LIFETIME_FAILURE]),
		MissedLifetimeProbes:  uint64(missed),
	}, nil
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
