// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidshm publishes snapshots to the Agent's v6 POSIX PID readers.
package pidshm

type Counters struct {
	AddToPageCacheLRU  uint32
	MarkPageAccessed   uint32
	AccountPageDirtied uint32
	MarkBufferDirty    uint32
}

type CachestatRow struct {
	PID      uint32
	Start    uint64 // /proc leader start ticks, used only to merge task identities.
	Comm     string
	CT       uint64
	Ratio    int64
	Dirty    int64
	Hit      int64
	Miss     int64
	Current  Counters
	Previous Counters
}

type DCStatCounters struct {
	Reference uint64
	Slow      uint64
	Miss      uint64
}

type DCStatRow struct {
	PID      uint32
	Start    uint64 // /proc leader start ticks, used only to merge task identities.
	Comm     string
	CT       uint64
	Current  DCStatCounters
	Previous DCStatCounters
}

// Row contains the contributions for one PID and process generation.
type Row struct {
	Cachestat *CachestatRow
	DCStat    *DCStatRow
}

type Snapshot struct {
	CachestatInterval uint32
	DCStatInterval    uint32
	Rows              []Row
}

type Writer interface {
	// Publish replaces the complete snapshot. Rows must be ordered by ascending PID.
	// Nonzero intervals mark live contributions even when there are no rows.
	// Rows are borrowed for the duration of Publish.
	Publish(Snapshot) error
	Close()
}
