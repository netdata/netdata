// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// chartedStatistics are the PowerDNS statistics that the charts show, by their names in the API
// (https://doc.powerdns.com/authoritative/performance.html#counters).
var chartedStatistics = []string{
	"udp-queries",
	"tcp-queries",
	"udp-answers",
	"tcp-answers",
	"query-cache-hit",
	"query-cache-miss",
	"packetcache-hit",
	"packetcache-miss",
	"query-cache-size",
	"packetcache-size",
	"key-cache-size",
	"meta-cache-size",
	"latency",
}

// newStatisticsMetric returns a measure set of gauges with a field per charted statistic. Unlike counters, they can
// carry a gap for a statistic that PowerDNS did not return, also on the first poll. The template turns the cumulative
// statistics into rates (incremental algorithm).
func newStatisticsMetric(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	fields := make([]metrix.MeasureFieldSpec, len(chartedStatistics))
	for i, name := range chartedStatistics {
		fields[i].Name = name
	}
	return store.Write().SnapshotMeter("").MeasureSetGauge("statistics", metrix.WithMeasureSetFields(fields...))
}

// newStatisticValues returns NaN, a gap, for every charted statistic.
func newStatisticValues() map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(chartedStatistics))
	for _, name := range chartedStatistics {
		values[name] = math.NaN()
	}
	return values
}
