// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	nginx        readings
	connections  readings
	ssl          readings
	httpRequests readings

	httpServerZones   entityGroup
	httpLocationZones entityGroup
	httpUpstreams     entityGroup
	httpPeers         entityGroup
	httpCaches        entityGroup
	streamServerZones entityGroup
	streamUpstreams   entityGroup
	streamPeers       entityGroup
	resolverZones     entityGroup
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		nginx:        newReadings(meter, "nginx", nginxFields(&nginxInfo{})),
		connections:  newReadings(meter, "connections", connectionFields(&connections{})),
		ssl:          newReadings(meter, "ssl", sslFields(&ssl{})),
		httpRequests: newReadings(meter, "http_requests", httpRequestFields(&httpRequests{})),

		httpServerZones:   newEntityGroup(meter, "http_server_zone", httpServerZoneFields(&httpServerZone{})),
		httpLocationZones: newEntityGroup(meter, "http_location_zone", httpZoneFields(&httpZone{})),
		httpUpstreams:     newEntityGroup(meter, "http_upstream", httpUpstreamFields(&httpUpstream{})),
		httpPeers:         newEntityGroup(meter, "http_upstream_server", httpPeerFields(&httpPeer{})),
		httpCaches:        newEntityGroup(meter, "http_cache", httpCacheFields(&httpCache{})),
		streamServerZones: newEntityGroup(meter, "stream_server_zone", streamServerZoneFields(&streamServerZone{})),
		streamUpstreams:   newEntityGroup(meter, "stream_upstream", streamUpstreamFields(&streamUpstream{})),
		streamPeers:       newEntityGroup(meter, "stream_upstream_server", streamPeerFields(&streamPeer{})),
		resolverZones:     newEntityGroup(meter, "resolver_zone", resolverZoneFields(&resolverZone{})),
	}
}

func (m *metrics) entityGroups() [9]*entityGroup {
	return [...]*entityGroup{
		&m.httpServerZones, &m.httpLocationZones, &m.httpUpstreams, &m.httpPeers, &m.httpCaches,
		&m.streamServerZones, &m.streamUpstreams, &m.streamPeers, &m.resolverZones,
	}
}

// readings is a snapshot measure set gauge: the only instrument that can keep the charts of a missing answer with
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
		specs = append(specs, metrix.MeasureFieldSpec{Name: field})
		gap = append(gap, math.NaN())
	}
	return readings{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap:                     metrix.MeasureSetPoint{Values: gap},
	}
}

func (r readings) observeGap(labels ...metrix.LabelSet) { r.ObservePoint(r.gap, labels...) }
