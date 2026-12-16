// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type tcpMetrics struct {
	status   metrix.StateSetInstrument
	duration metrix.SnapshotGauge
	latency  metrix.SnapshotGauge
}

func newTCPMetrics(meter metrix.SnapshotMeter) tcpMetrics {
	return tcpMetrics{
		status: meter.StateSet("tcp_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(tcpPortCheckStateSuccess, tcpPortCheckStateFailed, tcpPortCheckStateTimeout)),
		duration: meter.Gauge("tcp_state_duration"),
		latency:  meter.Gauge("tcp_latency"),
	}
}

// A MeasureSet can report a gap in both status flags and the duration without inventing a UDP state.
func newUDPMetrics(meter metrix.SnapshotMeter) metrix.SnapshotMeasureSetGauge {
	return meter.MeasureSetGauge("udp_port", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: udpPortCheckStateOpenFiltered},
		metrix.MeasureFieldSpec{Name: udpPortCheckStateClosed},
		metrix.MeasureFieldSpec{Name: "status_duration"},
	))
}

func (c *Collector) writeMetrics(now time.Time) {
	for _, p := range c.tcpPorts {
		p.metrics.status.Enable(p.status)
		p.metrics.duration.Observe(float64(now.Sub(p.statusChangeTs) / time.Second))
		p.metrics.latency.Observe(float64(p.latency))
	}

	// Keep ports discovered during Check even if the first poll misses them.
	// Write gaps first so a repeated port's successful reading always wins.
	for _, p := range c.udpPorts {
		if p.seen && !p.measured {
			p.metrics.ObservePoint(metrix.MeasureSetPoint{Values: []float64{math.NaN(), math.NaN(), math.NaN()}})
		}
	}
	for _, p := range c.udpPorts {
		if !p.measured {
			continue
		}
		open, closed := 1.0, 0.0
		if p.status == udpPortCheckStateClosed {
			open, closed = 0, 1
		}
		duration := float64(now.Sub(p.statusChangeTs) / time.Second)
		p.metrics.ObservePoint(metrix.MeasureSetPoint{Values: []float64{open, closed, duration}})
	}
}
