// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Keep the API's names so the response can fill the declared fields directly.
var statisticFields = []metrix.MeasureFieldSpec{
	{Name: "udp-queries"},
	{Name: "tcp-queries"},
	{Name: "udp-answers"},
	{Name: "tcp-answers"},
	{Name: "query-cache-hit"},
	{Name: "query-cache-miss"},
	{Name: "packetcache-hit"},
	{Name: "packetcache-miss"},
	{Name: "query-cache-size"},
	{Name: "packetcache-size"},
	{Name: "key-cache-size"},
	{Name: "meta-cache-size"},
	{Name: "latency"},
}

// A snapshot gauge measure set can represent missing fields even on the first poll.
// The template applies the incremental algorithm to the cumulative statistics.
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
