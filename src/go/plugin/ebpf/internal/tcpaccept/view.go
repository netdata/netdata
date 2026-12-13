// SPDX-License-Identifier: GPL-3.0-or-later

package tcpaccept

import (
	"cmp"
	"net/netip"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socketwindow"
)

type Row struct {
	Key
	CgroupID                         uint64
	Workload                         string
	Address                          netip.Addr
	Scope                            uint32
	Port                             uint16
	LatestOverflows, WindowOverflows uint64
	LastAffected                     time.Time
}

// View is immutable after publication. ObservationErrors is cumulative since
// attachment because observer failures are counted independently of detail cuts.
type View struct {
	socketwindow.Sample
	Rows              []Row
	ObservationErrors uint64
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

type listener struct {
	cgroupID uint64
	workload string
	address  netip.Addr
	scope    uint32
	port     uint16
}

// Window is owned by the polling job. Its zero value starts a new attachment.
type Window struct {
	recent socketwindow.Window[Key, listener]
}

func (w *Window) Reset() {
	w.recent.Reset()
}

func (w *Window) Add(interval Interval, observationErrors uint64, updateEvery int) *View {
	cut := socketwindow.Cut{
		From:      interval.From,
		Through:   interval.Through,
		ScanStart: interval.ScanStart,
		ScanEnd:   interval.ScanEnd,
	}
	sample := socketwindow.Add(&w.recent, cut, interval.Unattributed, interval.Groups, groupContribution, updateEvery)
	rows := socketwindow.Rows(&w.recent, interval.Through, snapshotRow)
	slices.SortFunc(rows, compareRows)
	return &View{Sample: sample, Rows: rows, ObservationErrors: observationErrors}
}

func groupContribution(group Group) socketwindow.Group[Key, listener] {
	return socketwindow.Group[Key, listener]{
		Key:         group.Key,
		HasMetadata: true,
		Metadata: listener{
			cgroupID: group.CgroupID,
			workload: group.Workload,
			address:  group.Address,
			scope:    group.Scope,
			port:     group.Port,
		},
		Count: group.Count,
	}
}

func snapshotRow(key Key, metadata listener, counts socketwindow.Counts) Row {
	return Row{
		Key:             key,
		CgroupID:        metadata.cgroupID,
		Workload:        metadata.workload,
		Address:         metadata.address,
		Scope:           metadata.scope,
		Port:            metadata.port,
		LatestOverflows: counts.Latest,
		WindowOverflows: counts.Window,
		LastAffected:    counts.LastAffected,
	}
}

func compareRows(a, b Row) int {
	if c := cmp.Compare(b.LatestOverflows, a.LatestOverflows); c != 0 {
		return c
	}
	if c := cmp.Compare(b.WindowOverflows, a.WindowOverflows); c != 0 {
		return c
	}
	if c := cmp.Compare(a.NetNS, b.NetNS); c != 0 {
		return c
	}
	return cmp.Compare(a.Listener, b.Listener)
}
