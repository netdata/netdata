// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter                        metrix.SnapshotMeter
	overview                     metrix.SnapshotMeasureSetGauge
	churn                        metrix.SnapshotMeasureSetCounter
	messages                     metrix.SnapshotMeasureSetCounter
	nodes, peers, vhosts, queues entityGroup
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")

	// Known entities must publish gaps even on the first poll after detection.
	// Only snapshot measure set gauges accept NaN. The template applies incremental
	// to their cumulative fields and absolute to counts and status flags.
	group := func(name string, fields ...string) entityGroup {
		values := make([]metrix.SampleValue, len(fields))
		for i := range values {
			values[i] = math.NaN()
		}
		return entityGroup{
			gauge: meter.MeasureSetGauge(name, measureFields(fields...)),
			gap: metrix.MeasureSetPoint{
				Values: values,
			},
			members: make(map[string]*entity),
		}
	}

	messageFields := []string{
		"ack",
		"confirm",
		"deliver",
		"get",
		"get_no_ack",
		"publish",
		"redeliver",
		"return_unroutable",
	}
	return metrics{
		meter: meter,
		overview: meter.MeasureSetGauge("overview", measureFields(
			"ready", "unacknowledged", "channels", "consumers", "connections", "queues", "exchanges",
		)),
		churn: meter.MeasureSetCounter("churn", measureFields(
			"connection_created", "connection_closed", "channel_created", "channel_closed",
			"queue_created", "queue_deleted", "queue_declared",
		)),
		messages: meter.MeasureSetCounter("messages", measureFields(append(messageFields,
			"publish_in", "publish_out", "deliver_no_ack", "get_empty", "deliver_get",
		)...)),
		nodes: group("node",
			"running", "down", "partition_clear", "partition_detected", "mem_clear", "mem_triggered",
			"disk_clear", "disk_triggered", "fds", "sockets", "procs", "run_queue", "memory", "disk_free", "uptime",
		),
		peers: group("peer", "received", "sent"),
		vhosts: group(
			"vhost",
			append([]string{"running", "stopped", "partial", "ready", "unacknowledged"}, messageFields...)...),
		queues: group("queue", append([]string{
			"running", "down", "idle", "crashed", "stopped", "minority", "terminated",
			"ready", "unacknowledged", "paged_out", "persistent",
		}, messageFields...)...),
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}

func flag(active bool) float64 {
	if active {
		return 1
	}
	return 0
}

func (stats *apiMessageStats) counters() map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"ack":               float64(stats.Ack),
		"confirm":           float64(stats.Confirm),
		"deliver":           float64(stats.Deliver),
		"get":               float64(stats.Get),
		"get_no_ack":        float64(stats.GetNoAck),
		"publish":           float64(stats.Publish),
		"redeliver":         float64(stats.Redeliver),
		"return_unroutable": float64(stats.ReturnUnroutable),
	}
}
