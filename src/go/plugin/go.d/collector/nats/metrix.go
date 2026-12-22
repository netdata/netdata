// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter metrix.SnapshotMeter

	health       metrix.StateSetInstrument
	server       readings
	httpEndpoint readings
	jetStream    readings

	accounts  entityGroup
	routes    entityGroup
	inbound   entityGroup // connections from remote gateways
	outbound  entityGroup // connections to remote gateways
	leafNodes entityGroup
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter: meter,
		health: meter.StateSet(
			"health_status",
			metrix.WithStateSetStates("ok", "error"),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		server:       newReadings(meter, "server", serverFields(&varzResponse{})),
		httpEndpoint: newReadings(meter, "http", map[string]metrix.SampleValue{"requests": 0}),
		jetStream:    newReadings(meter, "jetstream", jetStreamFields(&jszResponse{})),
		accounts:     newEntityGroup(meter, "account", accountFields(&accountInfo{})),
		routes:       newEntityGroup(meter, "route", routeFields(&routeInfo{})),
		inbound:      newEntityGroup(meter, "inbound", gatewayFields(&gatewayConnInfo{})),
		outbound:     newEntityGroup(meter, "outbound", gatewayFields(&gatewayConnInfo{})),
		leafNodes:    newEntityGroup(meter, "leaf", leafNodeFields(&leafNodeInfo{})),
	}
}

func (m *metrics) entityGroups() [5]*entityGroup {
	return [...]*entityGroup{&m.accounts, &m.routes, &m.inbound, &m.outbound, &m.leafNodes}
}

// readings is a snapshot measure set gauge: the only instrument that can keep every chart of a failed request with
// gaps. The chart template marks the cumulative fields as incremental.
type readings struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint // NaN in every field
}

// newReadings declares the fields of a write map, which ObserveFields then requires exactly.
func newReadings(meter metrix.SnapshotMeter, name string, fields map[string]metrix.SampleValue) readings {
	specs := make([]metrix.MeasureFieldSpec, 0, len(fields))
	gap := make([]metrix.SampleValue, 0, len(fields))
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		specs = append(specs, metrix.MeasureFieldSpec{
			Name: field,
		})
		gap = append(gap, math.NaN())
	}
	return readings{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap: metrix.MeasureSetPoint{
			Values: gap,
		},
	}
}

func (r readings) observeGap(labels metrix.LabelSet) {
	r.ObservePoint(r.gap, labels)
}

func newEntityGroup(meter metrix.SnapshotMeter, name string, fields map[string]metrix.SampleValue) entityGroup {
	return entityGroup{
		readings: newReadings(meter, name, fields),
		members:  make(map[entityKey]*entity),
	}
}
