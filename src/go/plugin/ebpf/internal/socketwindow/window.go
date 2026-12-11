// SPDX-License-Identifier: GPL-3.0-or-later

// Package socketwindow retains a bounded suffix of sealed socket event intervals.
package socketwindow

import (
	"slices"
	"time"
)

const (
	recentDuration  = time.Minute
	recentIntervals = 60
	recentKeys      = 4096
)

// Cut records the event interval and the scan that read its sealed data.
type Cut struct {
	From, Through, ScanStart, ScanEnd time.Time
}

// Sample records coverage for one immutable view.
type Sample struct {
	From, Through, LatestFrom, ScanStart, ScanEnd, Expires time.Time
	LatestGrouped, LatestUnattributed                      uint64
	WindowGrouped, WindowUnattributed                      uint64
	Warmup, Churn, Cadence, DetailGap                      bool
	attachment                                             *attachment
}

func (s *Sample) SampleAge() (time.Duration, bool) {
	age := time.Since(s.Through)
	return age, age >= 0 && age < s.Expires.Sub(s.Through)
}

func (s *Sample) SameAttachment(other *Sample) bool {
	return s.attachment == other.attachment
}

// Time uses the latest cut as the wall-clock anchor for the monotonic sample boundaries.
func (s *Sample) Time(t time.Time) time.Time {
	return s.Through.Add(t.Sub(s.Through))
}

type attachment struct {
	firstFrom time.Time
}

// Group describes an admitted key and its current display metadata.
type Group[K comparable, M any] struct {
	Key         K
	Metadata    M
	HasMetadata bool
	Count       uint64
}

type contribution[K comparable] struct {
	key   K
	count uint64
}

type retainedInterval[K comparable] struct {
	from, through time.Time
	groups        []contribution[K]
	unattributed  uint64
}

type aggregate[M any] struct {
	metadata             M
	total, last          uint64
	lastEnd, metadataEnd time.Time
}

// Window is owned by the polling job. Its zero value starts a new attachment.
type Window[K comparable, M any] struct {
	attachment                   *attachment
	intervals                    []retainedInterval[K]
	groups                       map[K]aggregate[M]
	grouped, unattributed        uint64
	churnThrough, cadenceThrough time.Time
	gapThrough                   time.Time
	gapPending                   bool
}

// Reset discards the suffix after an invalid sample. The next good interval
// marks the end of the detail gap.
func (w *Window[K, M]) Reset() {
	*w = Window[K, M]{attachment: w.attachment, gapPending: true}
}

// Add retains one interval. The native producer limits groups to 1024 unique keys.
func Add[K comparable, M, G any](
	w *Window[K, M], cut Cut, unattributed uint64, groups []G, unpack func(G) Group[K, M], updateEvery int,
) Sample {
	if w.attachment == nil {
		w.attachment = &attachment{firstFrom: cut.From}
	}
	if n := len(w.intervals); n > 0 && !cut.From.Equal(w.intervals[n-1].through) {
		w.Reset()
	}
	recovered := w.gapPending
	if recovered {
		w.gapThrough = cut.From
		w.gapPending = false
	}

	cutoff := cut.Through.Add(-recentDuration)
	for len(w.intervals) > 0 && !w.intervals[0].through.After(cutoff) {
		w.dropOldest()
	}
	if len(w.intervals) == recentIntervals {
		w.cadenceThrough = w.intervals[0].through
		w.dropOldest()
	}
	if w.groups == nil {
		w.groups = make(map[K]aggregate[M], len(groups))
	}

	current := retainedInterval[K]{
		from:         cut.From,
		through:      cut.Through,
		groups:       make([]contribution[K], 0, len(groups)),
		unattributed: unattributed,
	}
	var latestGrouped uint64
	for _, input := range groups {
		group := unpack(input)
		if group.Count == 0 {
			continue
		}
		current.groups = append(current.groups, contribution[K]{key: group.Key, count: group.Count})
		entry := w.groups[group.Key]
		entry.total += group.Count
		entry.last = group.Count
		entry.lastEnd = cut.Through
		if group.HasMetadata {
			entry.metadata = group.Metadata
			entry.metadataEnd = cut.Through
		}
		w.groups[group.Key] = entry
		latestGrouped += group.Count
	}
	w.intervals = append(w.intervals, current)
	w.grouped += latestGrouped
	w.unattributed += unattributed
	for len(w.groups) > recentKeys {
		w.churnThrough = w.intervals[0].through
		w.dropOldest()
	}

	from := w.intervals[0].from
	return Sample{
		From:               from,
		Through:            cut.Through,
		LatestFrom:         cut.From,
		ScanStart:          cut.ScanStart,
		ScanEnd:            cut.ScanEnd,
		Expires:            cut.Through.Add((time.Duration(updateEvery) + 1) * time.Second),
		LatestGrouped:      latestGrouped,
		LatestUnattributed: unattributed,
		WindowGrouped:      w.grouped,
		WindowUnattributed: w.unattributed,
		Warmup:             w.attachment.firstFrom.After(cutoff),
		Churn:              w.churnThrough.After(cutoff),
		Cadence:            w.cadenceThrough.After(cutoff) || from.Before(cutoff),
		DetailGap:          recovered || w.gapThrough.After(cutoff),
		attachment:         w.attachment,
	}
}

func (w *Window[K, M]) dropOldest() {
	oldest := w.intervals[0]
	for _, group := range oldest.groups {
		entry := w.groups[group.key]
		if entry.lastEnd.Equal(oldest.through) {
			delete(w.groups, group.key)
		} else {
			entry.total -= group.count
			if entry.metadataEnd.Equal(oldest.through) {
				var zero M
				entry.metadata = zero
			}
			w.groups[group.key] = entry
		}
		w.grouped -= group.count
	}
	w.unattributed -= oldest.unattributed
	w.intervals = slices.Delete(w.intervals, 0, 1)
}

type Counts struct {
	Latest, Window uint64
	LastAffected   time.Time
}

// Rows builds a separate snapshot without exposing the retained map.
func Rows[K comparable, M, R any](w *Window[K, M], through time.Time, build func(K, M, Counts) R) []R {
	rows := make([]R, 0, len(w.groups))
	for key, entry := range w.groups {
		counts := Counts{Window: entry.total, LastAffected: entry.lastEnd}
		if entry.lastEnd.Equal(through) {
			counts.Latest = entry.last
		}
		rows = append(rows, build(key, entry.metadata, counts))
	}
	return rows
}
