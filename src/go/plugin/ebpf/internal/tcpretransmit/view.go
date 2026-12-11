// SPDX-License-Identifier: GPL-3.0-or-later

package tcpretransmit

import (
	"cmp"
	"net/netip"
	"slices"
	"time"
)

const (
	recentDuration  = time.Minute
	recentIntervals = 60
	recentKeys      = 4096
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
	From, Through, LatestFrom, ScanStart, ScanEnd, Expires time.Time
	Rows                                                   []Row
	LatestGrouped, LatestUnattributed                      uint64
	WindowGrouped, WindowUnattributed, Untracked           uint64
	Warmup, Churn, Cadence, DetailGap                      bool
	attachment                                             *attachment
}

func (v *View) SampleAge() (time.Duration, bool) {
	if v == nil {
		return 0, false
	}
	age := time.Since(v.Through)
	return age, age >= 0 && age < v.Expires.Sub(v.Through)
}

func (v *View) SameAttachment(other *View) bool {
	return v != nil && other != nil && v.attachment == other.attachment
}

type attachment struct {
	firstFrom time.Time
}

type contribution struct {
	key   Key
	count uint64
}

type retainedInterval struct {
	from, through time.Time
	groups        []contribution
	unattributed  uint64
}

type aggregate struct {
	workload    string
	total, last uint64
	lastEnd     time.Time
	workloadEnd time.Time
}

// Window retains the recent sealed suffix for one attachment. It is owned by
// the polling job. Its zero value starts a new attachment.
type Window struct {
	attachment                   *attachment
	intervals                    []retainedInterval
	groups                       map[Key]aggregate
	grouped, unattributed        uint64
	churnThrough, cadenceThrough time.Time
	gapThrough                   time.Time
	gapPending                   bool
}

// Reset discards the suffix after an invalid sample. The next good interval
// marks the end of the detail gap.
func (w *Window) Reset() {
	*w = Window{attachment: w.attachment, gapPending: true}
}

func (w *Window) Add(interval Interval, untracked uint64, updateEvery int) *View {
	if w.attachment == nil {
		w.attachment = &attachment{firstFrom: interval.From}
	}
	if n := len(w.intervals); n > 0 && !interval.From.Equal(w.intervals[n-1].through) {
		w.Reset()
	}
	if w.gapPending {
		w.gapThrough = interval.From
		w.gapPending = false
	}

	cutoff := interval.Through.Add(-recentDuration)
	for len(w.intervals) > 0 && !w.intervals[0].through.After(cutoff) {
		w.dropOldest()
	}
	if len(w.intervals) == recentIntervals {
		w.cadenceThrough = w.intervals[0].through
		w.dropOldest()
	}
	if w.groups == nil {
		w.groups = make(map[Key]aggregate, len(interval.Groups))
	}

	current := retainedInterval{
		from:         interval.From,
		through:      interval.Through,
		groups:       make([]contribution, 0, len(interval.Groups)),
		unattributed: interval.Unattributed,
	}
	var latestGrouped uint64
	for _, group := range interval.Groups {
		if group.Count == 0 {
			continue
		}
		current.groups = append(current.groups, contribution{key: group.Key, count: group.Count})
		entry := w.groups[group.Key]
		entry.total += group.Count
		entry.last = group.Count
		entry.lastEnd = interval.Through
		if group.Workload != "" {
			entry.workload = group.Workload
			entry.workloadEnd = interval.Through
		}
		w.groups[group.Key] = entry
		latestGrouped += group.Count
	}
	w.intervals = append(w.intervals, current)
	w.grouped += latestGrouped
	w.unattributed += interval.Unattributed
	for len(w.groups) > recentKeys {
		w.churnThrough = w.intervals[0].through
		w.dropOldest()
	}

	from := w.intervals[0].from
	return &View{
		From:               from,
		Through:            interval.Through,
		LatestFrom:         interval.From,
		ScanStart:          interval.ScanStart,
		ScanEnd:            interval.ScanEnd,
		Expires:            interval.Through.Add((time.Duration(updateEvery) + 1) * time.Second),
		Rows:               w.rows(interval.Through),
		LatestGrouped:      latestGrouped,
		LatestUnattributed: interval.Unattributed,
		WindowGrouped:      w.grouped,
		WindowUnattributed: w.unattributed,
		Untracked:          untracked,
		Warmup:             w.attachment.firstFrom.After(cutoff),
		Churn:              w.churnThrough.After(cutoff),
		Cadence:            w.cadenceThrough.After(cutoff) || from.Before(cutoff),
		DetailGap:          w.gapThrough.After(cutoff),
		attachment:         w.attachment,
	}
}

func (w *Window) dropOldest() {
	oldest := w.intervals[0]
	for _, group := range oldest.groups {
		entry := w.groups[group.key]
		if entry.lastEnd.Equal(oldest.through) {
			delete(w.groups, group.key)
		} else {
			// An unresolved observation can outlive the last verified name.
			if entry.workloadEnd.Equal(oldest.through) {
				entry.workload = ""
			}
			entry.total -= group.count
			w.groups[group.key] = entry
		}
		w.grouped -= group.count
	}
	w.unattributed -= oldest.unattributed
	w.intervals = slices.Delete(w.intervals, 0, 1)
}

func (w *Window) rows(through time.Time) []Row {
	rows := make([]Row, 0, len(w.groups))
	for key, entry := range w.groups {
		row := Row{
			Key:            key,
			Workload:       entry.workload,
			WindowSegments: entry.total,
			LastAffected:   entry.lastEnd,
		}
		if entry.lastEnd.Equal(through) {
			row.LatestSegments = entry.last
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, compareRows)
	return rows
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
