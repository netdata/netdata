// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *collectorMetrics) write(status *statusResponse) {
	for i := range status.Connectors {
		m.writeConnector(&status.Connectors[i])
	}

	mem := status.JVM.Memory
	m.memoryFree.Observe(float64(mem.Free))
	m.memoryUsed.Observe(float64(mem.Total - mem.Free))

	for i := range status.JVM.MemoryPools {
		m.writeMemoryPool(&status.JVM.MemoryPools[i])
	}
}

func (m *collectorMetrics) writeConnector(conn *connectorStatus) {
	labels := m.meter.LabelSet(metrix.Label{Key: "connector_name", Value: conn.name()})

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

func (m *collectorMetrics) writeMemoryPool(pool *memoryPoolStatus) {
	labels := m.meter.LabelSet(
		metrix.Label{Key: "mempool_name", Value: pool.Name},
		metrix.Label{Key: "mempool_type", Value: pool.Type},
	)
	m.poolCommitted.Observe(float64(pool.UsageCommitted), labels)
	m.poolUsed.Observe(float64(pool.UsageUsed), labels)
	m.poolMax.Observe(float64(pool.UsageMax), labels)
}
