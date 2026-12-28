// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type queueMetrics struct {
	emails  metrix.SnapshotGauge
	sizeKiB metrix.SnapshotGauge
}

func newQueueMetrics(store metrix.CollectorStore) queueMetrics {
	meter := store.Write().SnapshotMeter("")

	return queueMetrics{
		emails:  meter.Gauge("queued_emails"),
		sizeKiB: meter.Gauge("queue_size_kib"),
	}
}

func (m *queueMetrics) write(queue queueSummary) {
	m.emails.Observe(float64(queue.emails))
	m.sizeKiB.Observe(float64(queue.sizeKiB))
}
