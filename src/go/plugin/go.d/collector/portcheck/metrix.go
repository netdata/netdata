// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type tcpMetrics struct {
	status         metrix.StateSetInstrument
	statusDuration metrix.SnapshotGauge
	connection     metrix.SnapshotMeasureSetGauge // a MeasureSet because its latency can have gaps, unlike a gauge
}

func newTCPMetrics(meter metrix.SnapshotMeter) tcpMetrics {
	return tcpMetrics{
		status: meter.StateSet(
			"tcp_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(tcpStatusSuccess, tcpStatusFailed, tcpStatusTimeout),
		),
		statusDuration: meter.Gauge("tcp_status_duration"),
		connection: meter.MeasureSetGauge("tcp", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name:  "latency",
				Float: true,
			},
		)),
	}
}

func (m tcpMetrics) observeLatency(milliseconds float64) {
	m.connection.ObservePoint(metrix.MeasureSetPoint{
		Values: []metrix.SampleValue{milliseconds},
	})
}

// udpMetrics is one MeasureSet because a check can have no result: its fields can have gaps, unlike a StateSet.
type udpMetrics struct {
	port metrix.SnapshotMeasureSetGauge
}

func newUDPMetrics(meter metrix.SnapshotMeter) udpMetrics {
	return udpMetrics{
		port: meter.MeasureSetGauge("udp_port", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: udpStatusOpenFiltered,
			},
			metrix.MeasureFieldSpec{
				Name: udpStatusClosed,
			},
			metrix.MeasureFieldSpec{
				Name: "status_duration",
			},
		)),
	}
}

func (m udpMetrics) observe(openFiltered, closed, statusDuration float64) {
	m.port.ObservePoint(metrix.MeasureSetPoint{
		Values: []metrix.SampleValue{openFiltered, closed, statusDuration},
	})
}
