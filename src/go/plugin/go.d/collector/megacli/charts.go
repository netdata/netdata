// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// MegaCLI charts keep the labels and capabilities from first discovery for
// the lifetime of the job. A device missing from a later poll reports gaps.
type deviceCharts struct {
	labels metrix.LabelSet
	values []float64
}

func (m *metrics) readAdapter(ad *megaAdapter) {
	ch := m.adapters[ad.number]
	if ch == nil {
		ch = &deviceCharts{
			labels: m.meter.LabelSet(metrix.Label{Key: "adapter_number", Value: ad.number}),
			values: make([]float64, len(adapterStates)),
		}
		m.adapters[ad.number] = ch
	}

	// An unrecognized state leaves all the known states inactive.
	state := strings.ReplaceAll(strings.ToLower(ad.state), " ", "_")
	clear(ch.values)
	for i, name := range adapterStates {
		if state == name {
			ch.values[i] = 1
		}
	}
}

func (m *metrics) readDrive(pd *megaPhysDrive) {
	ch := m.drives[pd.wwn]
	if ch == nil {
		ch = &deviceCharts{
			labels: m.meter.LabelSet(
				metrix.Label{Key: "wwn", Value: pd.wwn},
				metrix.Label{Key: "adapter_number", Value: pd.adapterNumber},
				metrix.Label{Key: "slot_number", Value: pd.slotNumber},
				metrix.Label{Key: "drive_position", Value: pd.drivePosition},
				metrix.Label{Key: "drive_type", Value: pd.pdType},
			),
			values: make([]float64, 2),
		}
		m.drives[pd.wwn] = ch
	}
	ch.values[0] = reading(pd.mediaErrorCount)
	ch.values[1] = reading(pd.predictiveFailureCount)
}

func (m *metrics) readBBU(bbu *megaBBU) bool {
	degradation, hasCapacity := calcCapDegradationPerc(bbu)
	ch := m.bbus[bbu.adapterNumber]
	if ch == nil {
		ch = &deviceCharts{
			labels: m.meter.LabelSet(
				metrix.Label{Key: "adapter_number", Value: bbu.adapterNumber},
				metrix.Label{Key: "battery_type", Value: bbu.batteryType},
			),
			values: make([]float64, 3),
		}
		m.bbus[bbu.adapterNumber] = ch
		if hasCapacity {
			m.capacity[bbu.adapterNumber] = &deviceCharts{
				labels: ch.labels,
				values: make([]float64, 1),
			}
		}
	}
	ch.values[0] = reading(bbu.rsoc)
	ch.values[1] = reading(bbu.cycleCount)
	ch.values[2] = reading(bbu.temperature)
	if capChart := m.capacity[bbu.adapterNumber]; capChart != nil && hasCapacity {
		capChart.values[0] = float64(degradation)
	}

	for _, value := range ch.values {
		if !math.IsNaN(value) {
			return true
		}
	}
	// Absolute charge counts for detection, but only relative charge is charted.
	return hasCapacity || !math.IsNaN(reading(bbu.asoc))
}
