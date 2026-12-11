// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package process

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
)

type reader struct {
	handle     *C.struct_nd_process_reader
	witnessErr error
}

// Open attaches scheduler probes and, when requested, native failed-create probes.
func Open(reportErrors bool) (Reader, error) {
	r, err := open(reportErrors, false, false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// OpenScoped includes lifecycle attribution and attempts to enable proc witnesses.
func OpenScoped(reportErrors bool) (ScopedReader, error) {
	r, witnessErr := open(reportErrors, true, true)
	if witnessErr == nil {
		return r, nil
	}

	r, err := open(reportErrors, true, false)
	if err != nil {
		return nil, err
	}
	r.witnessErr = witnessErr
	return r, nil
}

func open(reportErrors, scoped, witness bool) (*reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}

	var r reader
	var operation *C.char
	status := C.nd_process_open(&r.handle, C.bool(reportErrors), C.bool(scoped), C.bool(witness), &operation)
	if status != 0 {
		return nil, fmt.Errorf("process: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	return &r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return Snapshot{}, errors.New("process reader is closed")
	}
	var counts [C.ND_PROCESS_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_process_read(r.handle, &counts[0], &failedKey); status != 0 {
		return Snapshot{}, fmt.Errorf("read process_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	return Snapshot{
		Processes: uint64(counts[C.ND_PROCESS_START]),
		Threads:   uint64(counts[C.ND_PROCESS_THREAD_START]),
		Exited:    uint64(counts[C.ND_PROCESS_EXIT]),
		Released:  uint64(counts[C.ND_PROCESS_RELEASE]),
		Failed:    uint64(counts[C.ND_PROCESS_FAILED_CREATE]),
	}, nil
}

func (r *reader) Close() {
	C.nd_process_close(r.handle)
	r.handle = nil
}

func (r *reader) ReadScopeLoss() (ScopeLoss, error) {
	if r.handle == nil {
		return ScopeLoss{}, errors.New("process reader is closed")
	}
	var loss C.struct_nd_scope_loss
	if status := C.nd_process_read_scope_loss(r.handle, &loss); status != 0 {
		return ScopeLoss{}, fmt.Errorf("read scoped process loss: %w", syscall.Errno(-status))
	}
	return ScopeLoss{Activity: uint64(loss.activity), AppIdentity: uint64(loss.app_identity)}, nil
}

func (r *reader) Drain() (Batch, error) {
	if r.handle == nil {
		return Batch{}, errors.New("process reader is closed")
	}
	var raw C.struct_nd_scope_batch
	count := C.nd_process_drain(r.handle, &raw)
	if count < 0 {
		return Batch{}, fmt.Errorf("drain scoped process events: %w", syscall.Errno(-count))
	}
	return DecodeScopeBatch(unsafe.Pointer(&raw), int(count)), nil
}

// DecodeScopeBatch copies a native nd_scope_batch while its reader owns the records.
func DecodeScopeBatch(native unsafe.Pointer, count int) Batch {
	raw := (*C.struct_nd_scope_batch)(native)
	batch := Batch{
		Loss:        uint64(raw.loss.activity),
		ReleaseLoss: uint64(raw.loss.release),
		WitnessLoss: uint64(raw.loss.app_identity),
		Produced:    uint64(raw.produced),
		Consumed:    uint64(raw.consumed),
		More:        bool(raw.more),
	}
	if count != 0 {
		batch.Events = make([]Event, count)
	}
	for i, record := range unsafe.Slice(raw.events, count) {
		event := &batch.Events[i]
		*event = Event{
			Kind:   EventKind(record.kind),
			TimeNS: uint64(record.time_ns),
			Process: ProcessIdentity{
				TGID:        uint32(record.tgid),
				StartBootNS: uint64(record.group_birth_ns),
			},
			ImageID:  uint64(record.image_id),
			CgroupID: uint64(record.cgroup_id),
			Reader: ProcReader{
				PIDNamespace: uint32(record.reader_pidns),
				TID:          uint32(record.reader_tid),
			},
			SubjectPID: uint32(record.subject_pid),
		}
		switch event.Kind {
		case TaskExit, TaskRelease:
			event.ExitID = ExitIdentity{CPU: uint32(record.exit_cpu), Sequence: uint64(record.detail)}
		case VFSRead, VFSWrite, VFSOpen, VFSCreate, VFSUnlink, VFSFsync:
			event.Result = int64(record.detail)
		}
	}
	return batch
}

func (r *reader) SetWitnessReader(reader ProcReader) error {
	if r.handle == nil {
		return errors.New("process reader is closed")
	}
	if (reader.PIDNamespace == 0) != (reader.TID == 0) {
		return errors.New("process witness requires both a PID namespace and a TID")
	}
	if reader.TID != 0 && r.witnessErr != nil {
		return fmt.Errorf("%w: proc witness unavailable: %w", errors.ErrUnsupported, r.witnessErr)
	}
	status := C.nd_process_set_witness_reader(r.handle, C.uint32_t(reader.PIDNamespace), C.uint32_t(reader.TID))
	if status != 0 {
		return fmt.Errorf("set proc witness reader: %w", syscall.Errno(-status))
	}
	return nil
}
