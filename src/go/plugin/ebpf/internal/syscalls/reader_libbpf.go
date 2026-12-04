// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package syscalls

/*
#include "reader_libbpf.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

var syncKeys = map[string]uint{
	"sync": C.ND_SYNC, "syncfs": C.ND_SYNCFS, "msync": C.ND_MSYNC,
	"fsync": C.ND_FSYNC, "fdatasync": C.ND_FDATASYNC, "sync_file_range": C.ND_SYNC_FILE_RANGE,
}

type reader struct {
	handle   *C.struct_nd_syscall_reader
	attached uint32
}

func OpenMount() (Reader, error) {
	return open(1<<C.ND_MOUNT | 1<<C.ND_UMOUNT | 1<<C.ND_MOUNT_ERRORS | 1<<C.ND_UMOUNT_ERRORS)
}

func OpenSync(names []string) (Reader, error) {
	var wanted uint32
	for _, name := range names {
		key, ok := syncKeys[name]
		if !ok {
			return nil, fmt.Errorf("unknown sync syscall %q", name)
		}
		wanted |= 1 << key
	}
	if wanted == 0 {
		return nil, errors.New("select at least one sync syscall")
	}
	return open(wanted)
}

func open(wanted uint32) (Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, err
	}
	var r reader
	var attached C.uint32_t
	var operation *C.char
	if status := C.nd_syscall_open(&r.handle, C.uint32_t(wanted), &attached, &operation); status != 0 {
		return nil, fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	r.attached = uint32(attached)
	return &r, nil
}

func (r *reader) Read() (Snapshot, error) {
	if r.handle == nil {
		return nil, errors.New("syscall reader is closed")
	}
	var counts [C.ND_SYSCALL_COUNTERS]C.uint64_t
	var failedKey C.uint32_t
	if status := C.nd_syscall_read(r.handle, &counts[0], &failedKey); status != 0 {
		return nil, fmt.Errorf("read syscall_counts key %d: %w", failedKey, syscall.Errno(-status))
	}
	if r.attached&(1<<C.ND_MOUNT) != 0 {
		return Snapshot{
			"mount":  {Calls: uint64(counts[C.ND_MOUNT]), Errors: uint64(counts[C.ND_MOUNT_ERRORS])},
			"umount": {Calls: uint64(counts[C.ND_UMOUNT]), Errors: uint64(counts[C.ND_UMOUNT_ERRORS])},
		}, nil
	}
	result := make(Snapshot)
	for name, key := range syncKeys {
		if r.attached&(1<<key) != 0 {
			result[name] = Counts{Calls: uint64(counts[key])}
		}
	}
	return result, nil
}

func (r *reader) Close() {
	C.nd_syscall_close(r.handle)
	r.handle = nil
}
