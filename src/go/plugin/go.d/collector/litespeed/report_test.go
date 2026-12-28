// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportTotals_add(t *testing.T) {
	// Rates are in hundredths and throughputs in kilobits.
	tests := map[string]struct {
		reports       []string
		want          map[string]float64
		wantAdded     int
		wantMalformed int
	}{
		"each worker is truncated before the sum": {
			reports: []string{
				"BPS_IN: 0, BPS_OUT: 1.9\nREQ_RATE []: REQ_PER_SEC: 1.239, PUB_CACHE_HITS_PER_SEC: 0.009\n",
				"BPS_IN: 0, BPS_OUT: 0.9\nREQ_RATE []: REQ_PER_SEC: 2.349, PUB_CACHE_HITS_PER_SEC: 0.009\n",
			},
			want:      map[string]float64{"BPS_IN": 0, "BPS_OUT": 8, "REQ_PER_SEC": 357, "PUB_CACHE_HITS_PER_SEC": 0},
			wantAdded: 8,
		},
		"a field missing from one worker is the sum of the others": {
			reports: []string{
				"BPS_IN: 0\n",
				"BPS_IN: 3\nPLAINCONN: 5, AVAILCONN: 7\n",
			},
			want:      map[string]float64{"BPS_IN": 24, "PLAINCONN": 5, "AVAILCONN": 7},
			wantAdded: 4,
		},
		"virtual hosts and external applications are not counted": {
			reports: []string{
				"REQ_RATE []: REQ_PER_SEC: 2\n" +
					"REQ_RATE [example]: REQ_PER_SEC: 40\n" +
					"EXTAPP [CGI] [] [lscgid]: REQ_PER_SEC: 40\n",
			},
			want:      map[string]float64{"REQ_PER_SEC": 200},
			wantAdded: 1,
		},
		"readings without a finite value are skipped": {
			reports: []string{
				"BPS_IN: 1, BPS_OUT: NaN, SSL_BPS_IN: +Inf, SSL_BPS_OUT: x, garbage\n",
			},
			want:          map[string]float64{"BPS_IN": 8},
			wantAdded:     1,
			wantMalformed: 4,
		},
		"fields without a chart are not counted": {
			reports:   []string{"MAXCONN: 2000, PLAINCONN: 5\n"},
			want:      map[string]float64{"PLAINCONN": 5},
			wantAdded: 1,
		},
		"no line break at the end": {
			reports:   []string{"BPS_IN: 1"},
			want:      map[string]float64{"BPS_IN": 8},
			wantAdded: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			totals := newReportTotals()
			var added, malformed int
			for _, report := range test.reports {
				a, m := totals.add([]byte(report))
				added += a
				malformed += m
			}

			got := make(map[string]float64)
			for i, field := range reportFields {
				if !math.IsNaN(totals[i]) {
					got[field.name] = totals[i]
				}
			}
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantAdded, added)
			assert.Equal(t, test.wantMalformed, malformed)
		})
	}
}

func BenchmarkReportTotals_add(b *testing.B) {
	report, err := os.ReadFile("testdata/.rtreport")
	require.NoError(b, err)

	b.ReportAllocs()
	for b.Loop() {
		totals := newReportTotals()
		totals.add(report)
	}
}
