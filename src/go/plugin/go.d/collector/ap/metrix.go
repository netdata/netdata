// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type apMetrics struct {
	meter    metrix.SnapshotMeter
	stations metrix.SnapshotMeasureSetGauge
}

func newAPMetrics(store metrix.CollectorStore) apMetrics {
	meter := store.Write().SnapshotMeter("")
	// Only snapshot MeasureSet gauges can keep unavailable fields as gaps.
	// The byte, packet and issue totals use incremental charts.
	return apMetrics{
		meter: meter,
		stations: meter.MeasureSetGauge("station", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "clients",
			},
			metrix.MeasureFieldSpec{
				Name: "rx_bytes",
			},
			metrix.MeasureFieldSpec{
				Name: "tx_bytes",
			},
			metrix.MeasureFieldSpec{
				Name: "rx_packets",
			},
			metrix.MeasureFieldSpec{
				Name: "tx_packets",
			},
			metrix.MeasureFieldSpec{
				Name: "tx_retries",
			},
			metrix.MeasureFieldSpec{
				Name: "tx_failed",
			},
			metrix.MeasureFieldSpec{
				Name: "signal_avg",
			},
			metrix.MeasureFieldSpec{
				Name: "rx_bitrate",
			},
			metrix.MeasureFieldSpec{
				Name: "tx_bitrate",
			},
		)),
	}
}

func (m *apMetrics) write(ap accessPoint) {
	labels := m.meter.LabelSet(
		metrix.Label{
			Key:   "device",
			Value: ap.device,
		},
		metrix.Label{
			Key:   "ssid",
			Value: ap.ssid,
		},
	)
	s := ap.stations

	m.stations.ObserveFields(map[string]metrix.SampleValue{
		"clients":    reading(s.clients),
		"rx_bytes":   reading(s.rxBytes),
		"tx_bytes":   reading(s.txBytes),
		"rx_packets": reading(s.rxPackets),
		"tx_packets": reading(s.txPackets),
		"tx_retries": reading(s.txRetries),
		"tx_failed":  reading(s.txFailed),
		"signal_avg": stationAverage(s.signalAvg, s.clients),
		"rx_bitrate": stationAverage(s.rxBitrate, s.clients),
		"tx_bitrate": stationAverage(s.txBitrate, s.clients),
	}, labels)
}

// reading returns a station total, or NaN (a gap) when no station reported it.
func reading[T int64 | float64](v *T) float64 {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}

// stationAverage divides a station total by the number of connected stations, including those that did not report
// it. The result is in thousandths, truncated: the charts divide by 1000.
func stationAverage[T int64 | float64](total *T, clients *int64) float64 {
	if clients == nil || *clients == 0 {
		return math.NaN()
	}
	scaled := reading(total) / float64(*clients) * 1000
	if math.IsInf(scaled, 0) {
		return math.NaN()
	}
	return math.Trunc(scaled)
}
