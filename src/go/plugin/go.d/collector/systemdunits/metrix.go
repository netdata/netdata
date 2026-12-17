// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// unitMetrics reports 1 for the current state of a unit or a unit file and 0 for its other states. A state without a
// dimension is reported as 0 for all of them.
type unitMetrics struct {
	meter metrix.SnapshotMeter

	unitState       metrix.StateSetInstrument
	unitStatePoints map[string]metrix.StateSetPoint

	// Unlike a state set, a measure set can report that the state is unknown.
	unitFileState        metrix.SnapshotMeasureSetGauge
	unitFileStatePoints  map[string]metrix.MeasureSetPoint
	otherUnitFileState   metrix.MeasureSetPoint
	unknownUnitFileState metrix.MeasureSetPoint
}

func newUnitMetrics(store metrix.CollectorStore) unitMetrics {
	meter := store.Write().SnapshotMeter("")

	// All units share these points, so that a collection does not create one for every unit.
	unitStatePoints := make(map[string]metrix.StateSetPoint, len(unitStates))
	for _, state := range unitStates {
		unitStatePoints[state] = metrix.StateSetPoint{
			States: map[string]bool{state: true},
		}
	}

	unitFileFields := make([]metrix.MeasureFieldSpec, len(unitFileStates))
	unitFileStatePoints := make(map[string]metrix.MeasureSetPoint, len(unitFileStates))
	unknown := make([]metrix.SampleValue, len(unitFileStates))
	for i, state := range unitFileStates {
		unitFileFields[i].Name = strings.ReplaceAll(state, "-", "_")

		values := make([]metrix.SampleValue, len(unitFileStates))
		values[i] = 1
		unitFileStatePoints[state] = metrix.MeasureSetPoint{
			Values: values,
		}

		unknown[i] = math.NaN()
	}

	return unitMetrics{
		meter:               meter,
		unitState:           meter.StateSet("unit_state", metrix.WithStateSetStates(unitStates...)),
		unitStatePoints:     unitStatePoints,
		unitFileState:       meter.MeasureSetGauge("unit_file_state", metrix.WithMeasureSetFields(unitFileFields...)),
		unitFileStatePoints: unitFileStatePoints,
		otherUnitFileState: metrix.MeasureSetPoint{
			Values: make([]metrix.SampleValue, len(unitFileStates)),
		},
		unknownUnitFileState: metrix.MeasureSetPoint{
			Values: unknown,
		},
	}
}

func (m *unitMetrics) writeUnits(units []unit) {
	for _, u := range units {
		labels := m.meter.LabelSet(
			metrix.Label{
				Key:   "unit_name",
				Value: u.name,
			},
			metrix.Label{
				Key:   "unit_type",
				Value: u.typ,
			},
		)
		m.unitState.ObserveStateSet(m.unitStatePoints[u.state], labels)
	}
}

func (m *unitMetrics) writeUnitFiles(files []unitFile) {
	for _, file := range files {
		point, ok := m.unitFileStatePoints[file.state]
		if !ok {
			point = m.otherUnitFileState
		}
		m.unitFileState.ObservePoint(point, m.unitFileLabels(file))
	}
}

// writeUnitFileGaps keeps the charts of the unit files and leaves gaps in them.
func (m *unitMetrics) writeUnitFileGaps(files []unitFile) {
	for _, file := range files {
		m.unitFileState.ObservePoint(m.unknownUnitFileState, m.unitFileLabels(file))
	}
}

func (m *unitMetrics) unitFileLabels(file unitFile) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "unit_file_name",
			Value: file.name,
		},
		metrix.Label{
			Key:   "unit_file_type",
			Value: file.typ,
		},
	)
}
