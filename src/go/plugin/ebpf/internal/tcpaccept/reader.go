// SPDX-License-Identifier: GPL-3.0-or-later

// Package tcpaccept observes TCP accept queue overflows on local listeners.
package tcpaccept

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

// Counters are cumulative since attachment. Errors counts observation faults whose effect on event volume is unknown.
type Counters struct {
	Grouped, Unattributed, Errors uint64
}

// ErrBeforeSwitch leaves the active interval intact for the next successful poll.
var ErrBeforeSwitch = errors.New("TCP accept overflow interval still open")

// ErrUncertain means the reader must restore a known writer boundary before publishing detail.
var ErrUncertain = errors.New("TCP accept overflow map ownership is unknown")

// Reader is owned by one socket job. Recent seals the interval before Snapshot
// reads the independent cumulative counters. All operations are serialized.
type Reader interface {
	Recent(context.Context) (Interval, error)
	Snapshot() (Counters, error)
	Close()
}

// Key identifies one listening socket lifetime even among co-bound sockets.
type Key struct {
	NetNS, Listener uint64
}

// Group describes an affected listener at its first overflow in this interval.
type Group struct {
	Key
	CgroupID uint64
	Workload string
	Address  netip.Addr
	Scope    uint32
	Port     uint16
	Count    uint64
}

// Interval contains one sealed map. Through marks the start of the cut.
type Interval struct {
	From, Through, ScanStart, ScanEnd time.Time
	Groups                            []Group
	Unattributed                      uint64
}
