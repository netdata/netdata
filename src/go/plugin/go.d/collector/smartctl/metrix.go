// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// deviceMetrics keeps the readings of a device's last poll, which Collect
// writes every cycle until the next poll replaces them.
//
// Only snapshot MeasureSet gauges can report an unavailable field. A disk
// can lose any reading between Check and the first scheduled poll, when
// omitting the reading would also hide its chart or dimension.
type deviceMetrics struct {
	gauges     []deviceGauge
	status     *readingPair
	attrs      map[string]*readingPair // by SMART attribute ID
	scsiErrors []scsiErrorCounter
}

type deviceGauge struct {
	name   string
	read   func(*smartDevice) (int64, bool)
	metric metrix.SnapshotMeasureSetGauge // bound on the first reading
	values [1]float64
}

type scsiErrorCounter struct {
	op string // read, write or verify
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
		m.gauges[i].values[0] = math.NaN()
	}
	gaps := [2]float64{math.NaN(), math.NaN()}
	if m.status != nil {
		m.status.values = gaps
	}
	for _, counter := range m.scsiErrors {
		counter.values = gaps
	}
	for _, attr := range m.attrs {
		attr.values = gaps
	}
}

// read stores the readings of a poll response and reports whether it had any.
func (m *deviceMetrics) read(store metrix.CollectorStore, dev *smartDevice) bool {
	available := m.readGauges(store, dev)
	available = m.readStatus(dev) || available
	available = m.readSCSIErrors(dev) || available
	available = m.readAttributes(dev) || available
	return available
}

func (m *deviceMetrics) readGauges(store metrix.CollectorStore, dev *smartDevice) bool {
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
		g.values[0] = float64(value)
		available = true
	}
	return available
}

func (m *deviceMetrics) readStatus(dev *smartDevice) bool {
	passed, ok := dev.smartStatusPassed()
	if !ok || m.status == nil {
		return false
	}
	m.status.values = [2]float64{0, 1}
	if passed {
		m.status.values = [2]float64{1, 0}
	}
	return true
}

func (m *deviceMetrics) readSCSIErrors(dev *smartDevice) bool {
	if len(m.scsiErrors) == 0 {
		return false
	}
	available := false
	log := dev.data.Get("scsi_error_counter_log")
	for _, counter := range m.scsiErrors {
		fields := log.Get(counter.op)
		if v := fields.Get("total_errors_corrected"); v.Exists() {
			counter.values[0] = float64(v.Int())
			available = true
		}
		if v := fields.Get("total_uncorrected_errors"); v.Exists() {
			counter.values[1] = float64(v.Int())
			available = true
		}
	}
	return available
}

// readAttributes reads attributes by ID, which stays stable even if a later
// poll renames or omits a row.
func (m *deviceMetrics) readAttributes(dev *smartDevice) bool {
	available := false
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
			g.metric.ObservePoint(metrix.MeasureSetPoint{Values: g.values[:]})
		}
	}
	if m.status != nil {
		m.status.write()
	}
	for _, counter := range m.scsiErrors {
		counter.write()
	}
	for _, attr := range m.attrs {
		attr.write()
	}
}

func (p *readingPair) write() {
	p.metric.ObservePoint(metrix.MeasureSetPoint{Values: p.values[:]})
}
