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

func (m *apMetrics) observe(iface *iwInterface) {
	labels := m.meter.LabelSet(
		metrix.Label{
			Key:   "device",
			Value: iface.name,
		},
		metrix.Label{
			Key:   "ssid",
			Value: iface.ssid,
		},
	)
	s := iface.stats

	// Average over all connected stations, including those missing a reading.
	average := func(total float64) float64 {
		if s.clients == nil || *s.clients == 0 {
			return math.NaN()
		}
		scaled := total / float64(*s.clients) * 1000
		if math.IsInf(scaled, 0) {
			return math.NaN()
		}
		return math.Trunc(scaled)
	}

	m.stations.ObserveFields(map[string]metrix.SampleValue{
		"clients":    reading(s.clients),
		"rx_bytes":   reading(s.rxBytes),
		"tx_bytes":   reading(s.txBytes),
		"rx_packets": reading(s.rxPackets),
		"tx_packets": reading(s.txPackets),
		"tx_retries": reading(s.txRetries),
		"tx_failed":  reading(s.txFailed),
		"signal_avg": average(reading(s.signalAvg)),
		"rx_bitrate": average(reading(s.rxBitrate)),
		"tx_bitrate": average(reading(s.txBitrate)),
	}, labels)
}

func reading[T int64 | float64](v *T) float64 {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}
