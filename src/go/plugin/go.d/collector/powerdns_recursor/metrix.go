// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// chartedStatistics are the PowerDNS Recursor statistics that the charts show, by their names in the API
// (https://doc.powerdns.com/recursor/metrics.html).
var chartedStatistics = []string{
	"questions",
	"tcp-questions",
	"ipv6-questions",
	"all-outqueries",
	"tcp-outqueries",
	"ipv6-outqueries",
	"throttled-outqueries",
	"answers0-1",
	"answers1-10",
	"answers10-100",
	"answers100-1000",
	"answers-slow",
	"outgoing-timeouts",
	"outgoing4-timeouts",
	"outgoing6-timeouts",
	"over-capacity-drops",
	"query-pipe-full-drops",
	"too-old-drops",
	"truncated-drops",
	"empty-queries",
	"cache-hits",
	"cache-misses",
	"packetcache-hits",
	"packetcache-misses",
	"cache-entries",
	"packetcache-entries",
	"negcache-entries",
}

// newStatisticsMetric returns a measure set of gauges with a field per charted statistic. Unlike counters, they can
// carry a gap for a statistic that PowerDNS Recursor did not return, also on the first poll. The template turns the
// cumulative statistics into rates (incremental algorithm).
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
