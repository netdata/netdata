// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidshm publishes cachestat snapshots to the Agent's v6 POSIX PID readers.
package pidshm

type Counters struct {
	AddToPageCacheLRU  uint32
	MarkPageAccessed   uint32
	AccountPageDirtied uint32
	MarkBufferDirty    uint32
}

type CachestatRow struct {
	PID      uint32
	Comm     string
	CT       uint64
	Ratio    int64
	Dirty    int64
	Hit      int64
	Miss     int64
	Current  Counters
	Previous Counters
}

type Writer interface {
	// Publish replaces the complete snapshot. Rows must be ordered by ascending PID.
	// An empty snapshot keeps the cachestat contribution live without any PIDs.
	Publish([]CachestatRow) error
	Close()
}
