// SPDX-License-Identifier: GPL-3.0-or-later

package tcpretransmit

import (
	"cmp"
	"net/netip"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socketwindow"
)

// Key is the connecting cgroup and effective peer of a socket. NetNS is the
// socket's namespace cookie and Scope is the interface index for scoped IPv6.
// IPv4-mapped addresses retain their IPv6 family.
type Key struct {
	CgroupID, NetNS uint64
	Address         netip.Addr
	Port            uint16
	Scope           uint32
}

type Group struct {
	Key
	Workload string
	Count    uint64
}

// Interval is one sealed generation of the native maps. Through is the start
// of the rotation, and ScanStart and ScanEnd bracket reading the generation.
// Groups contains at most one contribution per key admitted by the native map.
type Interval struct {
	From, Through, ScanStart, ScanEnd time.Time
	Groups                            []Group
	Unattributed                      uint64
}

type Row struct {
	Key
	Workload                       string
	LatestSegments, WindowSegments uint64
	LastAffected                   time.Time
}

// View is immutable after publication. Its bounds use the collector's monotonic clock.
type View struct {
	socketwindow.Sample
	Rows      []Row
	Untracked uint64
}

func (v *View) SampleAge() (time.Duration, bool) {
	if v == nil {
		return 0, false
	}
	return v.Sample.SampleAge()
}

func (v *View) SameAttachment(other *View) bool {
	return v != nil && other != nil && v.Sample.SameAttachment(&other.Sample)
}

// Window is owned by the polling job. Its zero value starts a new attachment.
type Window struct {
	recent socketwindow.Window[Key, string]
}

func (w *Window) Reset() {
	w.recent.Reset()
}

func (w *Window) Add(interval Interval, untracked uint64, updateEvery int) *View {
	cut := socketwindow.Cut{
		From:      interval.From,
		Through:   interval.Through,
		ScanStart: interval.ScanStart,
		ScanEnd:   interval.ScanEnd,
	}
	sample := socketwindow.Add(&w.recent, cut, interval.Unattributed, interval.Groups, groupContribution, updateEvery)
	rows := socketwindow.Rows(&w.recent, interval.Through, snapshotRow)
	slices.SortFunc(rows, compareRows)
	return &View{Sample: sample, Rows: rows, Untracked: untracked}
}

func groupContribution(group Group) socketwindow.Group[Key, string] {
	return socketwindow.Group[Key, string]{Key: group.Key, Metadata: group.Workload, HasMetadata: group.Workload != "", Count: group.Count}
}

func snapshotRow(key Key, workload string, counts socketwindow.Counts) Row {
	return Row{
		Key:            key,
		Workload:       workload,
		LatestSegments: counts.Latest,
		WindowSegments: counts.Window,
		LastAffected:   counts.LastAffected,
	}
}

func compareRows(a, b Row) int {
	if c := cmp.Compare(b.LatestSegments, a.LatestSegments); c != 0 {
		return c
	}
	if c := cmp.Compare(b.WindowSegments, a.WindowSegments); c != 0 {
		return c
	}
	if c := cmp.Compare(a.CgroupID, b.CgroupID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.NetNS, b.NetNS); c != 0 {
		return c
	}
	if c := a.Address.Compare(b.Address); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
		return c
	}
	return cmp.Compare(a.Port, b.Port)
}
