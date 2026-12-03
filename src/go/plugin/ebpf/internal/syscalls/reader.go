// SPDX-License-Identifier: GPL-3.0-or-later

// Package syscalls reads host mount and filesystem synchronization counters.
package syscalls

type Counts struct {
	Calls  uint64
	Errors uint64
}

// Snapshot contains the cumulative counters for each attached syscall.
type Snapshot map[string]Counts

type Reader interface {
	Read() (Snapshot, error)
	Close()
}

func SyncNames() []string {
	return []string{"sync", "syncfs", "msync", "fsync", "fdatasync", "sync_file_range"}
}
