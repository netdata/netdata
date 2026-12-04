// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package irq

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

var errClosed = errors.New("IRQ reader is closed")

type reader struct {
	mu      sync.Mutex
	handle  *C.struct_nd_irq_reader
	names   [C.ND_IRQ_VECTOR_SLOTS]string
	devices []C.struct_nd_irq_device_sample
}

type hardReader struct{ *reader }

func OpenSoftIRQ() (Reader, error) {
	r, err := open(false)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func OpenHardIRQ() (HardReader, error) {
	r, err := open(true)
	if err != nil {
		return nil, err
	}
	return &hardReader{r}, nil
}

func open(hard bool) (*reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}

	var operation *C.char
	var attached C.uint32_t
	r := &reader{}
	if status := C.nd_irq_open(&r.handle, C.bool(hard), &attached, &operation); status != 0 {
		return nil, fmt.Errorf("start IRQ probes at %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	for key := range r.names {
		if attached&(1<<key) != 0 {
			r.names[key] = C.GoString(C.nd_irq_vector_name(C.bool(hard), C.uint32_t(key)))
		}
	}
	if hard {
		r.devices = make([]C.struct_nd_irq_device_sample, C.ND_IRQ_MAX_DEVICES)
	}
	return r, nil
}

func (r *reader) Read() (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handle == nil {
		return Snapshot{}, errClosed
	}

	var vectors [C.ND_IRQ_VECTOR_SLOTS]C.uint64_t
	var devices *C.struct_nd_irq_device_sample
	if len(r.devices) > 0 {
		devices = &r.devices[0]
	}
	var deviceCount, failedKey C.uint32_t
	var operation *C.char
	status := C.nd_irq_read(r.handle, &vectors[0], devices, &deviceCount, &operation, &failedKey)
	if status != 0 {
		return Snapshot{}, fmt.Errorf("%s key %d: %w", C.GoString(operation), failedKey, syscall.Errno(-status))
	}

	snapshot := Snapshot{Vectors: make(map[string]uint64)}
	for key, name := range r.names {
		if name != "" {
			snapshot.Vectors[name] = uint64(vectors[key])
		}
	}
	if devices != nil {
		snapshot.Devices = make(map[uint32]uint64, deviceCount)
		for _, sample := range r.devices[:deviceCount] {
			snapshot.Devices[uint32(sample.irq)] = uint64(sample.nanoseconds)
		}
		snapshot.DroppedDeviceSamples = uint64(vectors[C.ND_HARDIRQ_DEVICE_DROPS])
	}
	return snapshot, nil
}

func (r *hardReader) PruneDevices(irqs []uint32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.handle == nil {
		return errClosed
	}

	for _, irq := range irqs {
		if status := C.nd_irq_prune_device(r.handle, C.uint32_t(irq)); status != 0 {
			return fmt.Errorf("prune irq_devices key %d: %w", irq, syscall.Errno(-status))
		}
	}
	return nil
}

func (r *reader) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	C.nd_irq_close(r.handle)
	r.handle = nil
}
