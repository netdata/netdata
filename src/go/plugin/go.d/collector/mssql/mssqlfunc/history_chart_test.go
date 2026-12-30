// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNewTimeBars(t *testing.T) {
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		after, length time.Duration
		start, width  time.Duration
		count         int
	}{
		"no time":             {after: 30 * time.Second, width: time.Minute, count: 1},
		"seconds":             {after: 30 * time.Second, length: 10 * time.Second, width: time.Minute, count: 1},
		"an hour":             {length: time.Hour, width: time.Minute, count: 60},
		"an hour, not at :00": {after: 30 * time.Second, length: time.Hour, width: time.Minute, count: 61},
		"6 hours": {
			after:  time.Hour + 7*time.Minute,
			length: 6 * time.Hour,
			start:  time.Hour + 6*time.Minute,
			width:  6 * time.Minute,
			count:  61,
		},
		"a day": {length: 24 * time.Hour, width: 24 * time.Minute, count: 60},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			bars := newTimeBars(day.Add(test.after), day.Add(test.after+test.length))
			assert.Equal(t, test.width, bars.width)
			assert.Equal(t, test.start, bars.start.Sub(day))
			assert.Equal(t, test.count, bars.count)
		})
	}
}
