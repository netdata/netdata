// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var counterFields = []metrix.MeasureFieldSpec{
	{Name: "client_http.kbytes_in"},
	{Name: "client_http.kbytes_out"},
	{Name: "client_http.hit_kbytes_out"},
	{Name: "client_http.requests"},
	{Name: "client_http.hits"},
	{Name: "client_http.errors"},
	{Name: "server.all.kbytes_in"},
	{Name: "server.all.kbytes_out"},
	{Name: "server.all.requests"},
	{Name: "server.all.errors"},
}

// Snapshot gauge fields keep missing counters as gaps even on the first poll.
// The template marks the totals as incremental so the Agent computes rates.
func newCounters(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	meter := store.Write().SnapshotMeter("")
	return meter.MeasureSetGauge("counters", metrix.WithMeasureSetFields(counterFields...))
}

func newCounterValues() map[string]metrix.SampleValue {
	values := make(map[string]metrix.SampleValue, len(counterFields))
	for _, field := range counterFields {
		values[field.Name] = math.NaN()
	}
	return values
}
