// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var (
	// messageStatFields are the message statistics of virtual hosts and queues. The overview has more.
	messageStatFields = []string{
		"ack",
		"confirm",
		"deliver",
		"get",
		"get_no_ack",
		"publish",
		"redeliver",
		"return_unroutable",
	}
	vhostStates = []string{"running", "stopped", "partial"}
	queueStates = []string{"running", "down", "idle", "crashed", "stopped", "minority", "terminated"}
)

type metrics struct {
	meter    metrix.SnapshotMeter
	overview metrix.SnapshotMeasureSetGauge
	churn    metrix.SnapshotMeasureSetCounter
	messages metrix.SnapshotMeasureSetCounter

	nodes, peers, vhosts, queues entityGroup
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter: meter,
		overview: meter.MeasureSetGauge("overview", measureFields(
			"ready", "unacknowledged", "channels", "consumers", "connections", "queues", "exchanges",
		)),
		churn: meter.MeasureSetCounter("churn", measureFields(
			"connection_created", "connection_closed", "channel_created", "channel_closed",
			"queue_created", "queue_deleted", "queue_declared",
		)),
		messages: meter.MeasureSetCounter("messages", measureFields(slices.Concat(
			messageStatFields,
			[]string{"publish_in", "publish_out", "deliver_no_ack", "get_empty", "deliver_get"},
		)...)),
		nodes: newEntityGroup(meter, "node",
			"running", "down", "partition_clear", "partition_detected", "mem_clear", "mem_triggered",
			"disk_clear", "disk_triggered", "fds", "sockets", "procs", "run_queue", "memory", "disk_free", "uptime",
		),
		peers: newEntityGroup(meter, "peer", "received", "sent"),
		vhosts: newEntityGroup(meter, "vhost", slices.Concat(
			vhostStates,
			[]string{"ready", "unacknowledged"},
			messageStatFields,
		)...),
		queues: newEntityGroup(meter, "queue", slices.Concat(
			queueStates,
			[]string{"ready", "unacknowledged", "paged_out", "persistent"},
			messageStatFields,
		)...),
	}
}

// newEntityGroup uses a measure set gauge because only gauges accept NaN, and known entities must publish gaps even
// on the first poll after detection. The template applies incremental to the cumulative fields and absolute to
// counts and status flags.
func newEntityGroup(meter metrix.SnapshotMeter, name string, fields ...string) entityGroup {
	gap := make([]metrix.SampleValue, len(fields))
	for i := range gap {
		gap[i] = math.NaN()
	}
	return entityGroup{
		gauge: meter.MeasureSetGauge(name, measureFields(fields...)),
		gap: metrix.MeasureSetPoint{
			Values: gap,
		},
		members: make(map[string]*entity),
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
