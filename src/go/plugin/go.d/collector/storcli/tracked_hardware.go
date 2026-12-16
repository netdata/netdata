// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"cmp"
	"maps"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// trackedHardware is all the hardware reported since the job started, with the labels and sensors of its first
// report. It keeps its charts until the job stops: a reading missing from a later report is a gap.
type trackedHardware struct {
	controllers map[int]*trackedController // by controller number
	drives      map[string]trackedDrive    // by WWN
}

type trackedController struct {
	labels       metrix.LabelSet
	driver       string
	hasROCSensor bool
	bbus         []metrix.LabelSet // by BBU number
}

type trackedDrive struct {
	id             driveID
	labels         metrix.LabelSet
	hasTemperature bool
}

func newTrackedHardware() trackedHardware {
	return trackedHardware{
		controllers: make(map[int]*trackedController),
		drives:      make(map[string]trackedDrive),
	}
}

func (c *Collector) trackHardware(report *raidReport) {
	for _, controller := range report.controllers {
		c.trackController(controller, report.driver)
	}
	// The first controller that reports a drive owns its charts, so a drive with two paths has one set of them.
	ids := slices.SortedFunc(maps.Keys(report.drives), func(a, b driveID) int {
		return cmp.Compare(a.controllerNumber, b.controllerNumber)
	})
	for _, id := range ids {
		c.trackDrive(id, report.drives[id])
	}
}

func (c *Collector) trackController(controller *controllerInfo, reportDriver string) {
	number, driver := controller.Basics.Number, controller.Version.DriverName
	tracked, ok := c.hardware.controllers[number]
	if !ok {
		if driver != driverMegaRAID && driver != driverSAS {
			return
		}
		tracked = &trackedController{
			labels:       c.metrics.controllerLabels(controller),
			driver:       driver,
			hasROCSensor: controller.hasROCSensor(),
		}
		c.hardware.controllers[number] = tracked
	}
	if tracked.driver == driverMegaRAID && reportDriver == driverMegaRAID {
		for bbuNumber := len(tracked.bbus); bbuNumber < len(controller.BBUs); bbuNumber++ {
			labels := c.metrics.bbuLabels(number, bbuNumber, controller.BBUs[bbuNumber])
			tracked.bbus = append(tracked.bbus, labels)
		}
	}
}

func (c *Collector) trackDrive(id driveID, drive *driveInfo) {
	if _, ok := c.hardware.drives[id.wwn]; ok {
		return
	}
	c.hardware.drives[id.wwn] = trackedDrive{
		id:             id,
		labels:         c.metrics.driveLabels(id, drive),
		hasTemperature: !math.IsNaN(parseTemperature(drive.state.Temperature)),
	}
}
