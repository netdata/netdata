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
		"clients":    float64(s.clients),
		"rx_bytes":   stationSum(s.rxBytes, s.clients),
		"tx_bytes":   stationSum(s.txBytes, s.clients),
		"rx_packets": stationSum(s.rxPackets, s.clients),
		"tx_packets": stationSum(s.txPackets, s.clients),
		"tx_retries": stationSum(s.txRetries, s.clients),
		"tx_failed":  stationSum(s.txFailed, s.clients),
		"signal_avg": stationAverage(s.signalAvg, s.clients),
		"rx_bitrate": stationAverage(s.rxBitrate, s.clients),
		"tx_bitrate": stationAverage(s.txBitrate, s.clients),
	}, labels)
}

// stationSum returns a station total. Without connected stations the total is 0; with stations, a total that none of
// them reported is NaN (a gap).
func stationSum(total *int64, clients int64) float64 {
	switch {
	case total != nil:
		return float64(*total)
	case clients == 0:
		return 0
	default:
		return math.NaN()
	}
}

// stationAverage divides a station total by the number of connected stations, including those that did not report
// it. The result is in thousandths, truncated: the charts divide by 1000. Without a reading or a station it is NaN.
func stationAverage[T int64 | float64](total *T, clients int64) float64 {
	if total == nil || clients == 0 {
		return math.NaN()
	}
	scaled := float64(*total) / float64(clients) * 1000
	if math.IsInf(scaled, 0) {
		return math.NaN()
	}
	return math.Trunc(scaled)
}
