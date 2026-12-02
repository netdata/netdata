//go:build linux && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package pidshm

/*
#include <stdlib.h>
#include "pid_shm_linux.h"
*/
import "C"

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// MaxRows is the fixed capacity accepted by the v6 consumers.
const MaxRows = C.PID_SHM_MAX_ROWS

type linuxWriter struct {
	mu     sync.Mutex
	native *C.struct_pid_shm
	rows   []C.struct_ebpf_pid_stat
}

// Open creates the cachestat publisher using the fixed names of the v6 consumers.
func Open(updateEvery int) (Writer, error) {
	return openNamed("", "", updateEvery)
}

func openNamed(shm, sem string, updateEvery int) (Writer, error) {
	if updateEvery <= 0 || uint64(updateEvery) > math.MaxUint32 {
		return nil, fmt.Errorf("invalid v6 PID SHM collection interval %d", updateEvery)
	}

	var shmName, semName *C.char
	if shm != "" || sem != "" {
		if shm == "" || sem == "" || strings.ContainsRune(shm, 0) || strings.ContainsRune(sem, 0) {
			return nil, fmt.Errorf("invalid v6 PID SHM object names")
		}
		shmName = C.CString(shm)
		defer C.free(unsafe.Pointer(shmName))
		semName = C.CString(sem)
		defer C.free(unsafe.Pointer(semName))
	}

	var native *C.struct_pid_shm
	var operation *C.char
	if result := C.pid_shm_open(&native, shmName, semName, C.uint32_t(updateEvery), &operation); result != 0 {
		return nil, fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return &linuxWriter{native: native}, nil
}

func (w *linuxWriter) Publish(rows []CachestatRow) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native == nil {
		return fmt.Errorf("v6 PID SHM publisher is closed")
	}

	if len(rows) > MaxRows {
		return fmt.Errorf("v6 PID SHM holds %d rows, got %d", MaxRows, len(rows))
	}
	w.rows = slices.Grow(w.rows[:0], len(rows))[:len(rows)]
	var previousPID uint32
	for i, row := range rows {
		if row.PID <= previousPID {
			return fmt.Errorf("v6 PID SHM rows must have positive, strictly ascending PIDs")
		}
		previousPID = row.PID

		w.rows[i] = C.struct_ebpf_pid_stat{
			pid: C.uint32_t(row.PID),
			cachestat: C.struct_ebpf_publish_cachestat{
				ct:      C.uint64_t(row.CT),
				ratio:   C.int64_t(row.Ratio),
				dirty:   C.int64_t(row.Dirty),
				hit:     C.int64_t(row.Hit),
				miss:    C.int64_t(row.Miss),
				current: nativeCounters(row.Current),
				prev:    nativeCounters(row.Previous),
			},
		}
		comm, _, _ := strings.Cut(row.Comm, "\x00")
		commField := &w.rows[i].comm
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&commField[0])), len(commField)-1), comm)
	}

	var operation *C.char
	if result := C.pid_shm_publish(w.native, unsafe.SliceData(w.rows), C.size_t(len(w.rows)), &operation); result != 0 {
		return fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return nil
}

func nativeCounters(c Counters) C.struct_ebpf_cachestat {
	return C.struct_ebpf_cachestat{
		add_to_page_cache_lru: C.uint32_t(c.AddToPageCacheLRU),
		mark_page_accessed:    C.uint32_t(c.MarkPageAccessed),
		account_page_dirtied:  C.uint32_t(c.AccountPageDirtied),
		mark_buffer_dirty:     C.uint32_t(c.MarkBufferDirty),
	}
}

func (w *linuxWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native != nil {
		C.pid_shm_close(w.native)
		w.native = nil
		w.rows = nil
	}
}
