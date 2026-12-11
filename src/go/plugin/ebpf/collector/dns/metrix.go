// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

type collectorMetrics struct {
	questions          metrix.SnapshotCounter
	replies            [6]metrix.SnapshotCounter
	expirations        metrix.SnapshotCounter
	replyLatency       metrix.SnapshotHistogram
	pendingSkips       metrix.SnapshotCounter
	socketDrops        metrix.SnapshotCounter
	reassemblyDiscards metrix.SnapshotCounter
}

func newCollectorMetrics(meter metrix.SnapshotMeter) collectorMetrics {
	replies := meter.Vec("rcode").Counter("replies")
	return collectorMetrics{
		questions: meter.Counter("questions"),
		replies: [6]metrix.SnapshotCounter{
			native.RCodeSuccess:       replies.WithLabelValues("NOERROR"),
			native.RCodeNameError:     replies.WithLabelValues("NXDOMAIN"),
			native.RCodeServerFailure: replies.WithLabelValues("SERVFAIL"),
			native.RCodeRefused:       replies.WithLabelValues("REFUSED"),
			native.RCodeOther:         replies.WithLabelValues("other"),
			native.RCodeUnknown:       replies.WithLabelValues("unknown"),
		},
		expirations:        meter.Counter("expirations"),
		replyLatency:       meter.Histogram("reply_latency_microseconds"),
		pendingSkips:       meter.Counter("pending_skips"),
		socketDrops:        meter.Counter("socket_drops"),
		reassemblyDiscards: meter.Counter("reassembly_discards"),
	}
}

func (m collectorMetrics) observe(stats native.Stats) {
	m.questions.ObserveTotal(metrix.SampleValue(stats.Questions))
	for i, reply := range m.replies {
		reply.ObserveTotal(metrix.SampleValue(stats.Replies[i]))
	}
	m.expirations.ObserveTotal(metrix.SampleValue(stats.Expirations))
	m.replyLatency.ObservePoint(latency.Point(stats.LatencyBuckets, stats.LatencySumNanoseconds))
	m.pendingSkips.ObserveTotal(metrix.SampleValue(stats.PendingSkips))
	m.socketDrops.ObserveTotal(metrix.SampleValue(stats.SocketDrops))
	m.reassemblyDiscards.ObserveTotal(metrix.SampleValue(stats.ReassemblyDiscards))
}
