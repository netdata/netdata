// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

// reportFields are the charted readings of a worker report. Their order is the order of reportTotals and of the
// measure set fields.
var reportFields = [...]struct {
	name    string
	convert func(float64) float64
}{
	{"REQ_PER_SEC", toHundredths},
	{"REQ_PROCESSING", math.Trunc},
	{"BPS_IN", toKilobits},
	{"BPS_OUT", toKilobits},
	{"SSL_BPS_IN", toKilobits},
	{"SSL_BPS_OUT", toKilobits},
	{"AVAILCONN", math.Trunc},
	{"PLAINCONN", math.Trunc},
	{"AVAILSSL", math.Trunc},
	{"SSLCONN", math.Trunc},
	{"PUB_CACHE_HITS_PER_SEC", toHundredths},
	{"PRIVATE_CACHE_HITS_PER_SEC", toHundredths},
	{"STATIC_HITS_PER_SEC", toHundredths},
}

// toHundredths keeps two decimals of a rate. The chart template divides by 100.
func toHundredths(rate float64) float64 { return math.Trunc(rate * 100) }

// toKilobits converts a throughput, which LiteSpeed reports in kilobytes per second despite the BPS name.
func toKilobits(kilobytes float64) float64 { return math.Trunc(kilobytes) * 8 }

// reportTotals holds the sum over all workers of each of reportFields. A field that no worker reported is NaN, which
// leaves a gap on its chart.
type reportTotals [len(reportFields)]float64

func newReportTotals() reportTotals {
	var totals reportTotals
	for i := range totals {
		totals[i] = math.NaN()
	}
	return totals
}

// add adds the readings of one worker report. It returns how many readings it added and how many it skipped because
// they have no finite value.
func (t *reportTotals) add(report []byte) (added, malformed int) {
	for line := range bytes.Lines(report) {
		readings, ok := serverReadings(line)
		if !ok {
			continue
		}

		for reading := range strings.SplitSeq(string(readings), ",") {
			name, text, _ := strings.Cut(reading, ":")
			value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				malformed++
				continue
			}
			if t.addReading(strings.TrimSpace(name), value) {
				added++
			}
		}
	}
	return added, malformed
}

func (t *reportTotals) addReading(name string, value float64) bool {
	for i, field := range reportFields {
		if field.name != name {
			continue
		}
		if math.IsNaN(t[i]) {
			t[i] = 0
		}
		t[i] += field.convert(value)
		return true
	}
	return false
}

// serverReadings returns the "NAME: value" list of a line about the whole server. The other lines are about one
// virtual host ("REQ_RATE [name]:"), one external application, or the server version and uptime.
func serverReadings(line []byte) ([]byte, bool) {
	if readings, ok := bytes.CutPrefix(line, []byte("REQ_RATE []:")); ok {
		return readings, true
	}
	if bytes.HasPrefix(line, []byte("BPS_IN:")) ||
		bytes.HasPrefix(line, []byte("MAXCONN:")) ||
		bytes.HasPrefix(line, []byte("PLAINCONN:")) {
		return line, true
	}
	return nil, false
}
