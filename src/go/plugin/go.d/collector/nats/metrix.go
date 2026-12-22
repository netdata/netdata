// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter                                   metrix.SnapshotMeter
	health                                  metrix.StateSetInstrument
	server, endpoint, jetStream             readings
	account, route, inbound, outbound, leaf readings
}

func newMetrics(store metrix.CollectorStore) metrics {
	m := store.Write().SnapshotMeter("")
	return metrics{
		meter: m,
		health: m.StateSet(
			"health_status",
			metrix.WithStateSetStates("ok", "error"),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		server:    newReadings(m, "server", serverFields(&varzResponse{})),
		endpoint:  newReadings(m, "http", map[string]float64{"requests": 0}),
		jetStream: newReadings(m, "jetstream", jetStreamFields(&jszResponse{})),
		account:   newReadings(m, "account", accountFields(accountInfo{})),
		route:     newReadings(m, "route", routeFields(routeInfo{})),
		inbound:   newReadings(m, "inbound", gatewayFields(connectionInfo{})),
		outbound:  newReadings(m, "outbound", gatewayFields(connectionInfo{})),
		leaf:      newReadings(m, "leaf", leafFields(leafInfo{})),
	}
}

// Snapshot measure set gauges can publish NaN for an unavailable endpoint,
// including its counters. The template gives cumulative fields their incremental algorithm.
type readings struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

func newReadings(m metrix.SnapshotMeter, name string, fields map[string]float64) readings {
	specs := make([]metrix.MeasureFieldSpec, 0, len(fields))
	gap := make([]float64, 0, len(fields))
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		specs = append(specs, metrix.MeasureFieldSpec{
			Name: key,
		})
		gap = append(gap, math.NaN())
	}
	return readings{
		SnapshotMeasureSetGauge: m.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap: metrix.MeasureSetPoint{
			Values: gap,
		},
	}
}

func (r readings) observeGap(labels metrix.LabelSet) {
	r.ObservePoint(r.gap, labels)
}
