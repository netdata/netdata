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
	"slices"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachemetrics"
)

// MaxRows is the fixed capacity accepted by the v6 consumers.
const MaxRows = C.PID_SHM_MAX_ROWS

const semaphorePathPrefix = C.PID_SHM_SEM_PATH_PREFIX

type linuxWriter struct {
	mu     sync.Mutex
	native *C.struct_pid_shm
	rows   []C.struct_ebpf_pid_stat
}

// Open creates the publisher using the fixed names of the v6 consumers.
func Open() (Writer, error) {
	return openNamed("", "")
}

func openNamed(shm, sem string) (Writer, error) {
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
	if result := C.pid_shm_open(&native, shmName, semName, &operation); result != 0 {
		return nil, fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return &linuxWriter{native: native}, nil
}

func (w *linuxWriter) Publish(snapshot Snapshot) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.native == nil {
		return fmt.Errorf("v6 PID SHM publisher is closed")
	}

	var flags C.uint32_t
	if snapshot.CachestatInterval > 0 {
		flags |= C.EBPFGO_SHM_FLAG_CACHESTAT
	}
	if snapshot.DCStatInterval > 0 {
		flags |= C.EBPFGO_SHM_FLAG_DCSTAT
	}
	if snapshot.FDInterval > 0 {
		flags |= C.EBPFGO_SHM_FLAG_FD
		if snapshot.FDReportErrors {
			flags |= C.EBPFGO_SHM_FLAG_FD_ERRORS
		}
	}
	if snapshot.SocketInterval > 0 {
		flags |= C.EBPFGO_SHM_FLAG_SOCKET
	}
	if flags == 0 {
		return fmt.Errorf("v6 PID SHM snapshot has no live contributors")
	}

	rows := snapshot.Rows
	if len(rows) > MaxRows {
		return fmt.Errorf("v6 PID SHM holds %d rows, got %d", MaxRows, len(rows))
	}
	w.rows = slices.Grow(w.rows[:0], len(rows))[:len(rows)]
	var previousPID uint32
	for i, sample := range rows {
		var pid uint32
		var comm string
		var commCT uint64
		var row C.struct_ebpf_pid_stat
		if cache := sample.Cachestat; cache != nil {
			pid, comm, commCT = cache.PID, cache.Comm, cache.CT
			row.cachestat = C.struct_ebpf_publish_cachestat{
				ct:      C.uint64_t(cache.CT),
				ratio:   C.int64_t(cache.Ratio),
				dirty:   C.int64_t(cache.Dirty),
				hit:     C.int64_t(cache.Hit),
				miss:    C.int64_t(cache.Miss),
				current: nativeCounters(cache.Current),
				prev:    nativeCounters(cache.Previous),
			}
		}
		if dc := sample.DCStat; dc != nil {
			pid = dc.PID
			if dc.Comm != "" && (comm == "" || dc.CT >= commCT) {
				comm, commCT = dc.Comm, dc.CT
			}
			row.dc = nativeDCStat(dc, snapshot.DCStatInterval)
		}
		if fd := sample.FD; fd != nil {
			pid = fd.PID
			if fd.Comm != "" && (comm == "" || fd.CT >= commCT) {
				comm, commCT = fd.Comm, fd.CT
			}
			row.fd = nativeFD(fd, snapshot.FDInterval, flags&C.EBPFGO_SHM_FLAG_FD_ERRORS != 0)
		}
		if socket := sample.Socket; socket != nil {
			pid = socket.PID
			if socket.Comm != "" && (comm == "" || socket.CT >= commCT) {
				comm = socket.Comm
			}
			row.socket = nativeSocket(socket)
		}
		if pid <= previousPID {
			return fmt.Errorf("v6 PID SHM rows must have positive, strictly ascending PIDs")
		}
		previousPID = pid
		row.pid = C.uint32_t(pid)
		comm, _, _ = strings.Cut(comm, "\x00")
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&row.comm[0])), len(row.comm)-1), comm)
		w.rows[i] = row
	}

	// Give a slower live contributor its full stale window if the faster job stalls.
	interval := C.uint32_t(max(snapshot.CachestatInterval, snapshot.DCStatInterval, snapshot.FDInterval, snapshot.SocketInterval))
	var operation *C.char
	if result := C.pid_shm_publish(w.native, unsafe.SliceData(w.rows), C.size_t(len(w.rows)), flags, interval, &operation); result != 0 {
		return fmt.Errorf("%s: %w", C.GoString(operation), syscall.Errno(result))
	}
	return nil
}

func nativeDCStat(row *DCStatRow, interval uint32) C.struct_ebpf_publish_dcstat {
	current, previous := row.Current, row.Previous
	reference := max(current.Reference, previous.Reference) - previous.Reference
	miss := max(current.Miss, previous.Miss) - previous.Miss
	return C.struct_ebpf_publish_dcstat{
		ct:                    C.uint64_t(row.CT),
		ratio:                 C.int64_t(cachemetrics.HitRatio(reference, miss, 0)),
		cache_access:          C.int64_t(reference),
		curr:                  nativeDCStatCounters(current),
		prev:                  nativeDCStatCounters(previous),
		dcstat_update_every_s: C.uint32_t(interval),
	}
}

func nativeDCStatCounters(c DCStatCounters) C.struct_ebpf_publish_dcstat_pid {
	return C.struct_ebpf_publish_dcstat_pid{
		cache_access: C.uint64_t(c.Reference),
		file_system:  C.uint64_t(c.Slow),
		not_found:    C.uint64_t(c.Miss),
	}
}

func nativeFD(row *FDRow, interval uint32, reportErrors bool) C.struct_ebpf_publish_fd_stat {
	fd := C.struct_ebpf_publish_fd_stat{
		ct:                C.uint64_t(row.CT),
		open_call:         C.uint32_t(row.Open),
		close_call:        C.uint32_t(row.Close),
		fd_update_every_s: C.uint32_t(interval),
	}
	if reportErrors {
		fd.open_err = C.uint32_t(row.OpenErrors)
		fd.close_err = C.uint32_t(row.CloseErrors)
	}
	return fd
}

func nativeSocket(row *SocketRow) C.struct_ebpf_socket_publish_apps {
	return C.struct_ebpf_socket_publish_apps{
		bytes_sent:             C.uint64_t(row.BytesSent),
		bytes_received:         C.uint64_t(row.BytesReceived),
		call_tcp_sent:          C.uint64_t(row.TCPSent),
		call_tcp_received:      C.uint64_t(row.TCPReceived),
		retransmit:             0, // Timer-driven retransmits are published only at host scope.
		call_udp_sent:          C.uint64_t(row.UDPSent),
		call_udp_received:      C.uint64_t(row.UDPReceived),
		call_close:             C.uint64_t(row.TCPClose),
		call_tcp_v4_connection: C.uint64_t(row.TCPConnectIPv4),
		call_tcp_v6_connection: C.uint64_t(row.TCPConnectIPv6),
		socket_update_every_s:  C.uint32_t(row.WindowSeconds),
	}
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
