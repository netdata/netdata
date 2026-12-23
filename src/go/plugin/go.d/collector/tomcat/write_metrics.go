// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *collectorMetrics) write(status *serverStatusResponse) {
	for _, conn := range status.Connectors {
		labels := m.meter.LabelSet(metrix.Label{Key: "connector_name", Value: strings.Trim(conn.Name, `"`)})
		req := conn.RequestInfo
		m.requests.ObserveTotal(float64(req.RequestCount), labels)
		m.bytesReceived.ObserveTotal(float64(req.BytesReceived), labels)
		m.bytesSent.ObserveTotal(float64(req.BytesSent), labels)
		m.processingTime.ObserveTotal(float64(req.ProcessingTime), labels)
		m.errors.ObserveTotal(float64(req.ErrorCount), labels)

		threads := conn.ThreadInfo
		m.threadsIdle.Observe(float64(threads.CurrentThreadCount-threads.CurrentThreadsBusy), labels)
		m.threadsBusy.Observe(float64(threads.CurrentThreadsBusy), labels)
	}

	mem := status.JVM.Memory
	m.memoryFree.Observe(float64(mem.Free))
	m.memoryUsed.Observe(float64(mem.Total - mem.Free))

	for _, pool := range status.JVM.MemoryPools {
		labels := m.meter.LabelSet(
			metrix.Label{Key: "mempool_name", Value: strings.ReplaceAll(pool.Name, "'", "")},
			metrix.Label{Key: "mempool_type", Value: pool.Type},
		)
		m.poolCommitted.Observe(float64(pool.UsageCommitted), labels)
		m.poolUsed.Observe(float64(pool.UsageUsed), labels)
		m.poolMax.Observe(float64(pool.UsageMax), labels)
	}
}
