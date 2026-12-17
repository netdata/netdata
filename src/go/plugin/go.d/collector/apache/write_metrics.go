// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// write records a report, with gaps for the values that it does not have.
func (m *metrics) write(status *serverStatus, charts optionalCharts) {
	m.writeWorkers(status)
	m.writeScoreboard(status.scoreboard)
	if charts.connections {
		m.connections.ObserveFields(map[string]metrix.SampleValue{
			"total": reading(status.connections),
		})
	}
	if charts.asyncConnections {
		m.writeAsyncConnections(status)
	}
	if charts.extendedStatus {
		m.writeExtendedStatus(status)
	}
}

func (m *metrics) writeWorkers(status *serverStatus) {
	m.workers.ObserveFields(map[string]metrix.SampleValue{
		"idle": reading(status.idleWorkers),
		"busy": reading(status.busyWorkers),
	})
}

func (m *metrics) writeScoreboard(slots *scoreboard) {
	values := make(map[string]metrix.SampleValue, len(workerSlotStates))
	for _, state := range workerSlotStates {
		if slots == nil {
			values[state.name] = math.NaN()
		} else {
			values[state.name] = float64(slots[state.symbol])
		}
	}
	m.scoreboard.ObserveFields(values)
}

func (m *metrics) writeAsyncConnections(status *serverStatus) {
	m.asyncConnections.ObserveFields(map[string]metrix.SampleValue{
		"keepalive": reading(status.keepAliveConnections),
		"closing":   reading(status.closingConnections),
		"writing":   reading(status.writingConnections),
	})
}

func (m *metrics) writeExtendedStatus(status *serverStatus) {
	m.total.ObserveFields(map[string]metrix.SampleValue{
		"accesses":  reading(status.totalAccesses),
		"kilobytes": reading(status.totalKilobytes),
	})
	m.average.ObserveFields(map[string]metrix.SampleValue{
		"requests_per_second": reading(status.requestsPerSecond),
		"bytes_per_second":    reading(status.bytesPerSecond),
		"bytes_per_request":   reading(status.bytesPerRequest),
	})
	m.uptime.ObserveFields(map[string]metrix.SampleValue{
		"seconds": reading(status.uptime),
	})
}

// reading returns NaN, which the charts show as a gap, for a value that the report does not have.
func reading(value *int64) metrix.SampleValue {
	if value == nil {
		return math.NaN()
	}
	return float64(*value)
}
