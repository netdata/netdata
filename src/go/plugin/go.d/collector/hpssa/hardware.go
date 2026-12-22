// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// The hardware in one ssacli report. The values are the text ssacli printed, empty if it did not report them.
// The labels and charts are not reported: trackHardware sets them.

type controller struct {
	slot              string
	model             string
	status            string
	temperature       string
	cacheBoardPresent string
	cacheStatus       string
	cacheTemperature  string
	batteryStatus     string
	arrays            map[string]*array         // by ID
	unassignedDrives  map[string]*physicalDrive // by location

	charts controllerCharts
}

func (c *controller) hasCache() bool {
	return c.cacheBoardPresent == "True"
}

type array struct {
	id            string
	status        string
	interfaceType string
	arrayType     string
	logicalDrives map[string]*logicalDrive // by array ID: only the last logical drive of an array is kept

	labels metrix.LabelSet
}

type logicalDrive struct {
	id             string
	status         string
	diskName       string
	driveType      string
	physicalDrives map[string]*physicalDrive // by location

	labels metrix.LabelSet
}

type physicalDrive struct {
	location      string // port:box:bay
	status        string
	temperature   string
	interfaceType string
	driveType     string
	model         string

	charts physicalDriveCharts
}
