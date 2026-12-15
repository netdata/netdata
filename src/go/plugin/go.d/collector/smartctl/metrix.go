// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot MeasureSet gauges can report an unavailable field. A disk
// can lose any reading between Check and the first scheduled poll, when
// omitting the reading would also hide its chart or dimension.
type deviceMetrics struct {
	gauges []deviceGauge
	status *readingPair
	attrs  map[string]*readingPair
	scsi   []scsiErrors
}

type deviceGauge struct {
	read   func(*smartDevice) (int64, bool)
	metric metrix.SnapshotMeasureSetGauge
	value  [1]float64
	seen   bool
}

type scsiErrors struct {
	op string
	*readingPair
}

type readingPair struct {
	metric metrix.SnapshotMeasureSetGauge
	values [2]float64
}

func newReadingPair(meter metrix.SnapshotMeter, name, first, second string) *readingPair {
	return &readingPair{
		metric: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{Name: first}, metrix.MeasureFieldSpec{Name: second},
		)),
	}
}

// A poll replaces every reading, including those of sleeping and failed disks.
func (m *deviceMetrics) reset() {
	for i := range m.gauges {
		m.gauges[i].value[0] = math.NaN()
	}
	gaps := [2]float64{math.NaN(), math.NaN()}
	if m.status != nil {
		m.status.values = gaps
	}
	for _, log := range m.scsi {
		log.values = gaps
	}
	for _, attr := range m.attrs {
		attr.values = gaps
	}
}

func (m *deviceMetrics) read(dev *smartDevice) bool {
	available := false
	for i := range m.gauges {
		g := &m.gauges[i]
		if value, ok := g.read(dev); ok {
			g.value[0] = float64(value)
			g.seen = true
			available = true
		}
	}
	if passed, ok := dev.smartStatusPassed(); ok && m.status != nil {
		m.status.values = [2]float64{0, 1}
		if passed {
			m.status.values = [2]float64{1, 0}
		}
		available = true
	}

	if len(m.scsi) > 0 {
		log := dev.data.Get("scsi_error_counter_log")
		for _, row := range m.scsi {
			fields := log.Get(row.op)
			if v := fields.Get("total_errors_corrected"); v.Exists() {
				row.values[0] = float64(v.Int())
				available = true
			}
			if v := fields.Get("total_uncorrected_errors"); v.Exists() {
				row.values[1] = float64(v.Int())
				available = true
			}
		}
	}

	// Attribute IDs remain stable even if a later poll renames or omits a row.
	attrs, _ := dev.ataSmartAttributeTable()
	for _, attr := range attrs {
		reading := m.attrs[attr.id()]
		if reading == nil || !isSmartAttrChartable(attr) {
			continue
		}
		raw, _, _ := strings.Cut(strings.TrimSpace(attr.rawString()), " ")
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			reading.values[0] = float64(v)
			available = true
		}
		if v, err := strconv.ParseInt(attr.value(), 10, 64); err == nil {
			reading.values[1] = float64(v)
			available = true
		}
	}
	return available
}

func (m *deviceMetrics) write() {
	for i := range m.gauges {
		g := &m.gauges[i]
		if g.seen {
			g.metric.ObservePoint(metrix.MeasureSetPoint{Values: g.value[:]})
		}
	}
	if m.status != nil {
		m.status.write()
	}
	for _, row := range m.scsi {
		row.write()
	}
	for _, attr := range m.attrs {
		attr.write()
	}
}

func (p *readingPair) write() {
	p.metric.ObservePoint(metrix.MeasureSetPoint{Values: p.values[:]})
}
