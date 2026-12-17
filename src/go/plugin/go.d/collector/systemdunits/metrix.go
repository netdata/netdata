// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"math"
	"path/filepath"
	"slices"
	"strings"

	"github.com/coreos/go-systemd/v22/dbus"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter      metrix.SnapshotMeter
	unit       metrix.StateSetInstrument
	unitPoints map[string]metrix.StateSetPoint
	file       metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	// Each poll reuses the same five immutable state points for all units.
	points := make(map[string]metrix.StateSetPoint, len(unitStates))
	for _, state := range unitStates {
		points[state] = metrix.StateSetPoint{States: map[string]bool{state: true}}
	}

	fields := make([]metrix.MeasureFieldSpec, len(unitFileStates))
	for i, state := range unitFileStates {
		fields[i].Name = strings.ReplaceAll(state, "-", "_")
	}
	return metrics{
		meter:      meter,
		unit:       meter.StateSet("unit_state", metrix.WithStateSetStates(unitStates...)),
		unitPoints: points,
		file:       meter.MeasureSetGauge("unit_file_state", metrix.WithMeasureSetFields(fields...)),
	}
}

func (m *metrics) writeUnit(name, typ, state string) {
	labels := m.meter.LabelSet(
		metrix.Label{Key: "unit_name", Value: name},
		metrix.Label{Key: "unit_type", Value: typ},
	)
	// An unrecognized state leaves all the published indicators at zero.
	m.unit.ObserveStateSet(m.unitPoints[state], labels)
}

func (m *metrics) writeUnitFile(file dbus.UnitFile, available bool) {
	labels := m.meter.LabelSet(
		metrix.Label{Key: "unit_file_name", Value: filepath.Base(file.Path)},
		metrix.Label{Key: "unit_file_type", Value: strings.TrimPrefix(filepath.Ext(file.Path), ".")},
	)
	var values [len(unitFileStates)]float64
	if !available {
		// A failed refresh is a gap for every cached file. Only a successful list
		// can retire a file, and a StateSet cannot express missing values.
		for i := range values {
			values[i] = math.NaN()
		}
	} else if i := slices.Index(unitFileStates[:], strings.ToLower(file.Type)); i >= 0 {
		values[i] = 1
	}
	m.file.ObservePoint(metrix.MeasureSetPoint{Values: values[:]}, labels)
}
