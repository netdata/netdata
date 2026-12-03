// SPDX-License-Identifier: GPL-3.0-or-later

// Package syscalls reads host mount and filesystem synchronization counters.
package syscalls

import (
	"context"
	"errors"
)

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

// ReadSnapshot discards an in-flight sample if the job stops during the map read.
func ReadSnapshot(ctx context.Context, reader Reader) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, errors.New("syscall probes are not attached")
	}
	snapshot, readErr := reader.Read()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	return snapshot, nil
}

func SyncNames() []string {
	return []string{"sync", "syncfs", "msync", "fsync", "fdatasync", "sync_file_range"}
}
