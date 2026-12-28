// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFormatPeriod(t *testing.T) {
	start := time.Date(2026, 1, 1, 23, 30, 10, 0, time.UTC)

	assert.Equal(t, "2026-01-01 23:30 UTC", formatPeriod(start, start.Add(20*time.Second)))
	assert.Equal(t, "2026-01-01 23:30 to 23:45 UTC", formatPeriod(start, start.Add(15*time.Minute)))
	assert.Equal(t, "2026-01-01 23:30 to 2026-01-02 00:30 UTC", formatPeriod(start, start.Add(time.Hour)))
}

func TestFormatAge(t *testing.T) {
	for age, want := range map[time.Duration]string{
		-time.Minute:                 "just now", // the clock of the server can be ahead
		59 * time.Second:             "just now",
		time.Minute:                  "1 min ago",
		2*time.Hour - time.Second:    "119 min ago",
		2 * time.Hour:                "2 hours ago",
		48*time.Hour - time.Second:   "47 hours ago",
		72*time.Hour + 5*time.Minute: "3 days ago",
	} {
		assert.Equal(t, want, formatAge(age), age)
	}
}
