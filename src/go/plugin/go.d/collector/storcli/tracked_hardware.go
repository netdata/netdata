// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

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
	kind         controllerKind // unknown until StorCLI can read the controller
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
		c.trackController(controller)
	}
	for number := range report.failedControllers {
		c.trackFailedController(number)
	}
	// The first controller that reports a drive owns its charts, so a drive with two paths has one set of them.
	ids := slices.SortedFunc(maps.Keys(report.drives), func(a, b driveID) int {
		return cmp.Compare(a.controllerNumber, b.controllerNumber)
	})
	for _, id := range ids {
		c.trackDrive(id, report.drives[id])
	}
}

func (c *Collector) trackController(controller *controllerInfo) {
	number := controller.Basics.Number
	tracked := c.hardware.controllers[number]
	if tracked == nil || tracked.kind == kindUnknown {
		tracked = &trackedController{
			labels:       c.metrics.controllerLabels(controller),
			kind:         controller.kind(),
			hasROCSensor: controller.hasROCSensor(),
		}
		c.hardware.controllers[number] = tracked
	}
	if tracked.kind == kindMegaRAID {
		for bbuNumber := len(tracked.bbus); bbuNumber < len(controller.BBUs); bbuNumber++ {
			labels := c.metrics.bbuLabels(number, bbuNumber, controller.BBUs[bbuNumber])
			tracked.bbus = append(tracked.bbus, labels)
		}
	}
}

// trackFailedController gives a controller that StorCLI could not read yet a health chart.
func (c *Collector) trackFailedController(number int) {
	if c.hardware.controllers[number] != nil {
		return
	}
	var controller controllerInfo
	controller.Basics.Number = number
	c.hardware.controllers[number] = &trackedController{
		labels: c.metrics.controllerLabels(&controller),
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
