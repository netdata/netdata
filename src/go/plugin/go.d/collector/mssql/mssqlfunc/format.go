// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// oneLine returns the start of a text without line breaks.
func oneLine(text string, limit int) string {
	return strmutil.TruncateText(strings.Join(strings.Fields(text), " "), limit)
}

func formatCount(count int64, one, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", count, many)
}

// counted is formatCount for a name that only needs an s.
func counted(n int, name string) string {
	return formatCount(int64(n), name, name+"s")
}

func formatShare(share float64) string {
	if share > 0 && share < 0.01 {
		return "<1%"
	}
	return fmt.Sprintf("%.0f%%", 100*share)
}

func formatMilliseconds(value float64) string {
	switch {
	case value >= 1000:
		return fmt.Sprintf("%.2f s", value/1000)
	case value >= 100:
		return fmt.Sprintf("%.0f ms", value)
	case value >= 1:
		return fmt.Sprintf("%.2f ms", value)
	default:
		return fmt.Sprintf("%.3f ms", value)
	}
}

func formatUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// formatAge is a time for a text that the dashboard does not convert to the time zone of the user.
func formatAge(age time.Duration) string {
	switch {
	case age < time.Minute:
		return "just now"
	case age < 2*time.Hour:
		return fmt.Sprintf("%d min ago", age/time.Minute)
	case age < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", age/time.Hour)
	default:
		return fmt.Sprintf("%d days ago", age/(24*time.Hour))
	}
}

// formatPeriod leaves out what the end repeats from the start.
func formatPeriod(first, last time.Time) string {
	first, last = first.UTC().Truncate(time.Minute), last.UTC().Truncate(time.Minute)
	switch {
	case first.Equal(last):
		return formatUTC(first)
	case first.Format(time.DateOnly) == last.Format(time.DateOnly):
		return first.Format("2006-01-02 15:04") + " to " + last.Format("15:04 UTC")
	default:
		return first.Format("2006-01-02 15:04") + " to " + formatUTC(last)
	}
}

// joinNames returns a list such as "a, b and c".
func joinNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}
