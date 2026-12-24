// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) write(status *serverStatus) {
	m.total.ObserveFields(map[string]metrix.SampleValue{
		"accesses":  reading(status.totalAccesses),
		"kilobytes": reading(status.totalKilobytes),
	})
	m.servers.ObserveFields(map[string]metrix.SampleValue{
		"idle": reading(status.idleServers),
		"busy": reading(status.busyServers),
	})
	m.uptime.ObserveFields(map[string]metrix.SampleValue{
		"seconds": reading(status.uptime),
	})

	slots := status.scoreboard
	if slots == nil {
		slots = new(scoreboard)
		for i := range slots {
			slots[i] = math.NaN()
		}
	}
	m.scoreboard.ObservePoint(metrix.MeasureSetPoint{Values: slots[:]})
}

func reading(v *int64) metrix.SampleValue {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}
