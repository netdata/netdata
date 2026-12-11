// SPDX-License-Identifier: GPL-3.0-or-later

// Package process reads Linux task lifecycle counters and optional scope events.
package process

// Snapshot contains cumulative events since the probes attached.
type Snapshot struct {
	Processes uint64
	Threads   uint64
	Exited    uint64
	Released  uint64
	Failed    uint64
}

// Reader owns the probes and their counters. Its owner serializes calls.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

type EventKind uint32

const (
	ProcessStart EventKind = iota
	ThreadStart
	TaskExit
	TaskRelease
	FailedCreate
	ProcWitness
	SwapRead
	SwapWrite
	ShmGet
	ShmAt
	ShmDt
	ShmCtl
	VFSRead
	VFSWrite
	VFSOpen
	VFSCreate
	VFSUnlink
	VFSFsync
	OOMVictim
	EventKindCount
)

// A VFS completion updates its call total and, depending on its result, an
// error or byte total. These additional indexes are never sent by the kernel.
const (
	VFSReadError EventKind = EventKindCount + iota
	VFSWriteError
	VFSOpenError
	VFSCreateError
	VFSUnlinkError
	VFSFsyncError
	VFSReadBytes
	VFSWriteBytes
	ScopeTotalCount
)

// ProcessIdentity identifies a thread group across exec and PID reuse.
type ProcessIdentity struct {
	TGID        uint32 // initial PID namespace
	StartBootNS uint64 // original leader's birth time on CLOCK_BOOTTIME
}

// ExitIdentity pairs a task exit and its release within one scoped reader.
// A release may have no pair when the task was already exiting at attachment.
type ExitIdentity struct {
	CPU      uint32
	Sequence uint64
}

// ProcReader identifies one userspace thread making proc stat observations.
type ProcReader struct {
	PIDNamespace uint32 // active PID namespace inode
	TID          uint32 // thread ID in that namespace
}

type Event struct {
	Kind       EventKind
	TimeNS     uint64          // initial time namespace CLOCK_MONOTONIC
	Process    ProcessIdentity // a witness with a zero TGID is invalid
	ImageID    uint64          // process exec generation, frozen at exit for a paired release
	CgroupID   uint64
	Result     int64 // signed return value for a VFS completion
	ExitID     ExitIdentity
	Reader     ProcReader // ProcWitness only
	SubjectPID uint32     // ProcWitness only, in the proc mount's PID namespace
}

type Batch struct {
	Events      []Event
	Loss        uint64 // cumulative scope capture failures, including ReleaseLoss
	ReleaseLoss uint64 // cumulative failed release ring publications
	WitnessLoss uint64 // cumulative proc witness capture failures

	Produced uint64 // ring producer position sampled after the loss counters
	Consumed uint64 // ring consumer position after this drain
	More     bool   // unconsumed reservations remained after this drain
}

// ScopeLoss contains cumulative scope capture failures since probes attached.
type ScopeLoss struct {
	Activity    uint64 // scoped event failures, including failed release publications
	AppIdentity uint64 // proc witness capture failures
}

type ScopedReader interface {
	Reader

	// ReadScopeLoss samples the capture counters without consuming events.
	ReadScopeLoss() (ScopeLoss, error)

	// Drain copies one bounded chunk without waiting. An empty chunk may
	// still be blocked by an uncommitted reservation. After receiving an
	// apps scan, drain through the first batch's Produced position to see
	// every witness committed before that scan completed. This fence also
	// covers records reserved before losses already reported by the batch.
	Drain() (Batch, error)

	// SetWitnessReader selects the apps collection thread. Pass a zero
	// identity to turn off proc observations. An unsupported proc hook
	// returns an error when enabling without interrupting lifecycle events.
	SetWitnessReader(ProcReader) error
}
