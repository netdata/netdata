// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The states of the status charts.
var (
	controllerHealthStates = []string{"healthy", "unhealthy"}
	controllerStates       = []string{"optimal", "degraded", "partially_degraded", "failed"}
	bbuStates              = []string{"healthy", "unhealthy", "na"}
	smartAlertStates       = []string{"active", "inactive"}
)

// raidMetrics writes snapshot MeasureSet gauges, the instrument that can record an unavailable reading. The drive
// errors are totals: charts.yaml turns them into rates.
type raidMetrics struct {
	meter            metrix.SnapshotMeter
	controllerHealth metrix.SnapshotMeasureSetGauge
	controllerStatus metrix.SnapshotMeasureSetGauge
	bbuStatus        metrix.SnapshotMeasureSetGauge
	roc              metrix.SnapshotMeasureSetGauge
	bbu              metrix.SnapshotMeasureSetGauge
	driveErrors      metrix.SnapshotMeasureSetGauge
	driveSMARTAlert  metrix.SnapshotMeasureSetGauge
	drive            metrix.SnapshotMeasureSetGauge
}

func newRAIDMetrics(store metrix.CollectorStore) raidMetrics {
	meter := store.Write().SnapshotMeter("")
	gauge := func(name string, fields ...string) metrix.SnapshotMeasureSetGauge {
		specs := make([]metrix.MeasureFieldSpec, len(fields))
		for i, field := range fields {
			specs[i].Name = field
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...))
	}
	return raidMetrics{
		meter:            meter,
		controllerHealth: gauge("controller_health", controllerHealthStates...),
		controllerStatus: gauge("controller_status", controllerStates...),
		bbuStatus:        gauge("controller_bbu_status", bbuStates...),
		roc:              gauge("controller_roc", "temperature"),
		bbu:              gauge("bbu", "temperature"),
		driveErrors:      gauge("phys_drive_errors", "media", "other", "predictive_failures"),
		driveSMARTAlert:  gauge("phys_drive_smart_alert", smartAlertStates...),
		drive:            gauge("phys_drive", "temperature"),
	}
}

func (m *raidMetrics) controllerLabels(controller *controllerInfo) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "controller_number",
			Value: strconv.Itoa(controller.Basics.Number),
		},
		metrix.Label{
			Key:   "model",
			Value: strings.TrimSpace(controller.Basics.Model),
		},
		metrix.Label{
			Key:   "driver_name",
			Value: controller.Version.DriverName,
		},
	)
}

func (m *raidMetrics) bbuLabels(controllerNumber, bbuNumber int, bbu bbuInfo) metrix.LabelSet {
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "controller_number",
			Value: strconv.Itoa(controllerNumber),
		},
		metrix.Label{
			Key:   "bbu_number",
			Value: strconv.Itoa(bbuNumber),
		},
		metrix.Label{
			Key:   "model",
			Value: bbu.Model,
		},
	)
}

func (m *raidMetrics) driveLabels(id driveID, drive *driveInfo) metrix.LabelSet {
	enclosure, slot := drive.location()
	return m.meter.LabelSet(
		metrix.Label{
			Key:   "controller_number",
			Value: strconv.Itoa(id.controllerNumber),
		},
		metrix.Label{
			Key:   "wwn",
			Value: id.wwn,
		},
		metrix.Label{
			Key:   "enclosure_number",
			Value: enclosure,
		},
		metrix.Label{
			Key:   "slot_number",
			Value: slot,
		},
		metrix.Label{
			Key:   "media_type",
			Value: drive.summary.MediaType,
		},
	)
}
