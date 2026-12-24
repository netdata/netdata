// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	info, connections, ssl, httpRequests            metricSet
	httpCaches, httpServerZones, httpLocationZones  entityGroup
	httpUpstreams, httpPeers                        entityGroup
	streamServerZones, streamUpstreams, streamPeers entityGroup
	resolvers                                       entityGroup
}

// A missing endpoint must leave a gap even for counters and state flags,
// including on the first poll after detection. Only snapshot measure set
// gauges accept NaN. The template marks cumulative fields as incremental.
type metricSet struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

func newMetricSet(meter metrix.SnapshotMeter, name string, fields ...string) metricSet {
	specs := make([]metrix.MeasureFieldSpec, len(fields))
	gap := make([]float64, len(fields))
	for i, field := range fields {
		specs[i].Name = field
		gap[i] = math.NaN()
	}
	return metricSet{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap:                     metrix.MeasureSetPoint{Values: gap},
	}
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		info:        newMetricSet(meter, "nginx", "uptime"),
		connections: newMetricSet(meter, "connections", "accepted", "dropped", "active", "idle"),
		ssl: newMetricSet(meter, "ssl",
			"handshakes", "handshakes_failed", "session_reuses", "no_common_protocol", "no_common_cipher",
			"handshake_timeout", "peer_rejected_cert", "verify_failures_no_cert", "verify_failures_expired_cert",
			"verify_failures_revoked_cert", "verify_failures_hostname_mismatch", "verify_failures_other",
		),
		httpRequests: newMetricSet(meter, "http_requests", "total", "current"),
		httpCaches: newEntityGroup(meter, "http_cache",
			"state_warm", "state_cold", "size", "served_responses", "written_responses", "bypassed_responses",
			"served_bytes", "written_bytes", "bypassed_bytes",
		),
		httpServerZones: newEntityGroup(meter, "http_server_zone",
			"requests_processing", "requests", "requests_discarded", "bytes_received", "bytes_sent",
			"responses_1xx", "responses_2xx", "responses_3xx", "responses_4xx", "responses_5xx",
		),
		httpLocationZones: newEntityGroup(meter, "http_location_zone",
			"requests", "requests_discarded", "bytes_received", "bytes_sent",
			"responses_1xx", "responses_2xx", "responses_3xx", "responses_4xx", "responses_5xx",
		),
		httpUpstreams: newEntityGroup(meter, "http_upstream", "zombies", "keepalive", "peers"),
		httpPeers: newEntityGroup(meter, "http_upstream_server",
			"active", "state_up", "state_down", "state_draining", "state_unavail", "state_checking", "state_unhealthy",
			"bytes_received", "bytes_sent", "requests", "responses_1xx", "responses_2xx", "responses_3xx", "responses_4xx",
			"responses_5xx", "response_time", "header_time", "downtime",
		),
		streamServerZones: newEntityGroup(meter, "stream_server_zone",
			"connections", "connections_processing", "connections_discarded", "bytes_received", "bytes_sent",
			"sessions_2xx", "sessions_4xx", "sessions_5xx",
		),
		streamUpstreams: newEntityGroup(meter, "stream_upstream", "zombies", "peers"),
		streamPeers: newEntityGroup(meter, "stream_upstream_server",
			"active", "connections", "state_up", "state_down", "state_unavail", "state_checking", "state_unhealthy",
			"bytes_received", "bytes_sent", "downtime",
		),
		resolvers: newEntityGroup(meter, "resolver_zone",
			"requests_name", "requests_srv", "requests_addr", "responses_noerror", "responses_formerr", "responses_servfail",
			"responses_nxdomain", "responses_notimp", "responses_refused", "responses_timedout", "responses_unknown",
		),
	}
}
