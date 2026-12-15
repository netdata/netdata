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
	name   string
	read   func(*smartDevice) (int64, bool)
	metric metrix.SnapshotMeasureSetGauge
	value  [1]float64
}

type scsiErrors struct {
	op string
	*readingPair
}

type readingPair struct {
	metric metrix.SnapshotMeasureSetGauge
	values [2]float64
}

func deviceMeter(store metrix.CollectorStore, dev *smartDevice) metrix.SnapshotMeter {
	return store.Write().SnapshotMeter("").WithLabels(
		metrix.Label{Key: "device_name", Value: dev.deviceName()},
		metrix.Label{Key: "device_type", Value: dev.deviceType()},
		metrix.Label{Key: "model_name", Value: dev.modelName()},
		metrix.Label{Key: "serial_number", Value: dev.serialNumber()},
	)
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

func (m *deviceMetrics) read(store metrix.CollectorStore, dev *smartDevice) bool {
	available := false
	var meter metrix.SnapshotMeter
	for i := range m.gauges {
		g := &m.gauges[i]
		value, ok := g.read(dev)
		if !ok {
			continue
		}
		// Bind labels on the first reading. The SSD log may become
		// readable after attachment with new model and serial data.
		if g.metric == nil {
			if meter == nil {
				meter = deviceMeter(store, dev)
			}
			g.metric = meter.MeasureSetGauge(g.name, metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "value"}))
		}
		g.value[0] = float64(value)
		available = true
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
		if g.metric != nil {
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
