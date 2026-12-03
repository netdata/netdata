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
	CT       uint64 // CLOCK_BOOTTIME nanoseconds for the reader freshness token.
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
	CT       uint64 // CLOCK_BOOTTIME nanoseconds for the reader freshness token.
	Current  DCStatCounters
	Previous DCStatCounters
}

// FDRow carries the file descriptor deltas for a single collection interval.
type FDRow struct {
	PID         uint32
	Start       uint64 // /proc leader start ticks, used only to merge task identities.
	Comm        string
	CT          uint64 // CLOCK_BOOTTIME nanoseconds for the reader freshness token.
	Open        uint32
	Close       uint32
	OpenErrors  uint32
	CloseErrors uint32
}

// SocketRow carries the socket deltas for a single collection interval.
type SocketRow struct {
	WindowSeconds  uint32 // Common rate divisor for this socket sample.
	PID            uint32
	Start          uint64 // /proc leader start ticks, used only to merge task identities.
	Comm           string
	CT             uint64 // CLOCK_BOOTTIME nanoseconds, used to choose the shared comm.
	BytesSent      uint64
	BytesReceived  uint64
	TCPSent        uint64
	TCPReceived    uint64
	UDPSent        uint64
	UDPReceived    uint64
	TCPClose       uint64
	TCPConnectIPv4 uint64
	TCPConnectIPv6 uint64
}

// Row contains the contributions for one PID and process generation.
type Row struct {
	Cachestat *CachestatRow
	DCStat    *DCStatRow
	FD        *FDRow
	Socket    *SocketRow
}

type Snapshot struct {
	CachestatInterval uint32
	DCStatInterval    uint32
	FDInterval        uint32
	FDReportErrors    bool
	SocketInterval    uint32
	Rows              []Row
}

type Writer interface {
	// Publish replaces the complete snapshot. Rows must be ordered by ascending PID.
	// Nonzero intervals mark live contributions even when there are no rows.
	// Rows are borrowed for the duration of Publish.
	Publish(Snapshot) error
	Close()
}
