// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// IDs of the rows that tell what the history does not know. No other row of these tables has them.
const (
	unsampledRowID       = "unsampled"
	missingBlockersRowID = "blockers_missing"
)

// gapsListed is the highest number of single times in the column Gaps.
const gapsListed = 10

// unsampledRow tells what the history does not know about a timeframe. The times without samples have one row together,
// because a table with a row for each of them hides its own data.
type unsampledRow struct {
	id, name    string
	first, last time.Time
	note        string
	gaps        string // the single times, one per line
}

// unsampledRows returns at most two rows: one for the times without samples, and one for the samples that lack blockers.
// The parts are in order of time, and so are the samples, which do not overlap. The note says without what the time is.
func unsampledRows(
	parts []sessionhistory.Unsampled,
	samples []sessionhistory.SampledPart,
	after, before time.Time,
	without string,
) []unsampledRow {
	var unsampled, incomplete []sessionhistory.Unsampled
	reported := false
	for _, part := range parts {
		if !part.Sampled() {
			unsampled = append(unsampled, part)
			reported = reported || part.Reported
		}
		// The samples in a gap are made from reports and can lack blockers too. Then the gap belongs to both rows.
		if part.MissingHeads {
			incomplete = append(incomplete, part)
		}
	}

	var rows []unsampledRow
	if len(unsampled) > 0 {
		times := make(unsampledTimes, len(unsampled))
		for i, part := range splitBySamples(unsampled, samples) {
			times[i] = unsampledTime{unsampled[i], part.without}
		}
		row := times.row("without " + without)
		row.id = unsampledRowID
		row.name = missingShare(times.total(), before.Sub(after)) + " not recorded"
		if reported {
			row.note += " Blocking History has the lock waits that SQL Server reported meanwhile."
		}
		rows = append(rows, row)
	}
	if len(incomplete) > 0 {
		times := make(unsampledTimes, len(incomplete))
		for i, part := range splitBySamples(incomplete, samples) {
			times[i] = unsampledTime{incomplete[i], part.with}
		}
		row := times.row("with missing blockers")
		row.id, row.name = missingBlockersRowID, "Blockers missing"
		row.note += " The order of the rows can be wrong."
		rows = append(rows, row)
	}
	return rows
}

// missingShare returns the missing part of a timeframe in percent. It does not round to 0% or 100%, because these say that
// nothing is missing, or that nothing is recorded.
func missingShare(missing, timeframe time.Duration) string {
	percent := 100 * float64(missing) / float64(timeframe)
	switch {
	case missing >= timeframe:
		return "100%"
	case percent < 1:
		return "<1%"
	case percent > 99:
		return ">99%"
	default:
		return fmt.Sprintf("%.0f%%", percent)
	}
}

type sampledSplit struct{ with, without time.Duration }

// splitBySamples returns how much of each part has samples and how much has none. Blocking History has gaps with samples
// that were made from reports. Where parts overlap, only the first one counts.
func splitBySamples(parts []sessionhistory.Unsampled, samples []sessionhistory.SampledPart) []sampledSplit {
	split := make([]sampledSplit, len(parts))
	var counted time.Time
	next := 0
	for i, part := range parts {
		from := later(part.From, counted)
		if !from.Before(part.To) {
			continue
		}
		counted = part.To
		for ; next < len(samples) && samples[next].From.Before(part.To); next++ {
			with := earlier(samples[next].To, part.To).Sub(later(samples[next].From, from))
			split[i].with += max(0, with)
			if samples[next].To.After(part.To) {
				break // the next part can have the rest of this sample
			}
		}
		split[i].without = part.To.Sub(from) - split[i].with
	}
	return split
}

// unsampledTime is a part of the timeframe and the time of it that counts.
type unsampledTime struct {
	sessionhistory.Unsampled
	counted time.Duration
}

// unsampledTimes are in order of time.
type unsampledTimes []unsampledTime

func (t unsampledTimes) total() time.Duration {
	var total time.Duration
	for _, part := range t {
		total += part.counted
	}
	return total
}

func (t unsampledTimes) row(what string) unsampledRow {
	row := unsampledRow{
		first: t[0].From,
		last:  t[0].To,
		note:  formatGapDuration(t.total()) + " " + what,
		gaps:  t.list(),
	}
	for _, part := range t {
		row.last = later(row.last, part.To)
	}
	if len(t) > 1 {
		row.note += fmt.Sprintf(", in %d parts", len(t))
	}
	text, counted, only := t.mainReason()
	if only {
		row.note += fmt.Sprintf(". %s.", text)
	} else {
		row.note += fmt.Sprintf(". For %s of it: %s.", formatGapDuration(counted), text)
	}
	return row
}

// mainReason returns the reason with the most time, and whether it is the only one.
func (t unsampledTimes) mainReason() (text string, counted time.Duration, only bool) {
	byText := make(map[string]time.Duration)
	for _, part := range t {
		byText[part.Text] += part.counted
	}
	text = t[0].Text
	for _, part := range t { // in order of time, so that the answer is always the same
		if byText[part.Text] > byText[text] {
			text = part.Text
		}
	}
	return text, byText[text], len(byText) == 1
}

// list returns the longest parts in order of time, one per line, and a line for the rest.
func (t unsampledTimes) list() string {
	listed := slices.Clone(t)
	slices.SortStableFunc(listed, func(a, b unsampledTime) int { return cmp.Compare(b.counted, a.counted) })
	rest := listed[min(len(listed), gapsListed):]
	listed = listed[:len(listed)-len(rest)]
	slices.SortStableFunc(listed, func(a, b unsampledTime) int { return a.From.Compare(b.From) })

	lines := make([]string, 0, len(listed)+1)
	for _, part := range listed {
		from, to := part.From.UTC(), part.To.UTC()
		end := to.Format(time.TimeOnly)
		if from.Format(time.DateOnly) != to.Format(time.DateOnly) {
			end = to.Format(time.DateTime)
		}
		lines = append(lines, fmt.Sprintf("%s to %s UTC: %s", from.Format(time.DateTime), end, part.Text))
	}
	if len(rest) > 0 {
		lines = append(lines, fmt.Sprintf("and %d more, %s in total", len(rest), formatGapDuration(rest.total())))
	}
	return strings.Join(lines, "\n")
}

// gapsColumnMeta describes the column with the single times. It is hidden, and the dashboard shows it in the details of
// a row.
func gapsColumnMeta(times string) funcapi.ColumnMeta {
	meta := textColumnMeta(
		"Gaps",
		fmt.Sprintf("The single times %s, and why. Lists the %d longest.", times, gapsListed),
	)
	meta.Sortable, meta.Filter = false, funcapi.FieldFilterNone
	meta.Wrap = true
	return meta
}
