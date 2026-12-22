// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only charted StatisticItems are part of the snapshot.
var statisticFields = []metrix.MeasureFieldSpec{
	{Name: "questions"},
	{Name: "tcp-questions"},
	{Name: "ipv6-questions"},
	{Name: "all-outqueries"},
	{Name: "tcp-outqueries"},
	{Name: "ipv6-outqueries"},
	{Name: "throttled-outqueries"},
	{Name: "answers0-1"},
	{Name: "answers1-10"},
	{Name: "answers10-100"},
	{Name: "answers100-1000"},
	{Name: "answers-slow"},
	{Name: "outgoing-timeouts"},
	{Name: "outgoing4-timeouts"},
	{Name: "outgoing6-timeouts"},
	{Name: "over-capacity-drops"},
	{Name: "query-pipe-full-drops"},
	{Name: "too-old-drops"},
	{Name: "truncated-drops"},
	{Name: "empty-queries"},
	{Name: "cache-hits"},
	{Name: "cache-misses"},
	{Name: "packetcache-hits"},
	{Name: "packetcache-misses"},
	{Name: "cache-entries"},
	{Name: "packetcache-entries"},
	{Name: "negcache-entries"},
}

// Snapshot gauge fields support gaps even on the first poll. The template marks
// cumulative statistics as incremental so the Agent still computes their rates.
func newStatistics(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	meter := store.Write().SnapshotMeter("")
	return meter.MeasureSetGauge("statistics", metrix.WithMeasureSetFields(statisticFields...))
}

func newStatisticValues() map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(statisticFields))
	for _, field := range statisticFields {
		values[field.Name] = math.NaN()
	}
	return values
}
