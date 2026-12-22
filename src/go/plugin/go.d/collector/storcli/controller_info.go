// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"cmp"
	"math"
	"strings"
)

// controllerKind tells which readings a controller has.
type controllerKind string

const (
	kindUnknown  controllerKind = ""
	kindMegaRAID controllerKind = "MegaRAID"
	kindHBA      controllerKind = "HBA"
)

// controllerInfo is one controller in the output of storcli-controllers-info (/cALL show all).
type controllerInfo struct {
	Basics struct {
		Number int    `json:"Controller"`
		Model  string `json:"Model"`
	} `json:"Basics"`
	Version struct {
		DriverName string `json:"Driver Name"`
	} `json:"Version"`
	Status struct {
		Controller *string    `json:"Controller Status"` // newer StorCLI versions do not report it for HBAs
		BBU        *textValue `json:"BBU Status"`
	} `json:"Status"`
	Hardware struct {
		ROCSensor         string `json:"Temperature Sensor for ROC"`
		ROCTemperature    *int   `json:"ROC temperature(Degree Celsius)"`
		ROCTemperatureOld *int   `json:"ROC temperature(Degree Celcius)"` // as older StorCLI versions spell it
	} `json:"HwCfg"`
	BBUs           []bbuInfo  `json:"BBU_Info"`
	PhysicalDrives []struct{} `json:"PD LIST"`
}

type bbuInfo struct {
	Model       string `json:"Model"`
	Temperature string `json:"Temp"`
}

// kind is decided by the driver. Each operating system has its own drivers, and Windows has one per generation.
func (c *controllerInfo) kind() controllerKind {
	driver := strings.ToLower(c.Version.DriverName)
	switch {
	case driver == "megaraid_sas", // Linux
		driver == "mrsas",                    // FreeBSD
		strings.HasPrefix(driver, "megasas"), // Windows: megasas2.sys, megasas35.sys
		strings.HasPrefix(driver, "percsas"): // Windows, Dell PERC: PercSas3.sys
		return kindMegaRAID
	case driver == "mpt3sas", // Linux
		driver == "mpr",                       // FreeBSD
		strings.HasPrefix(driver, "lsi_sas3"), // Windows: lsi_sas3.sys
		strings.HasPrefix(driver, "itsas35"):  // Windows: ItSas35
		return kindHBA
	default:
		return kindUnknown
	}
}

// hasDrives reports whether this is a MegaRAID controller with drives. An HBA alone does not cause a drives query.
func (c *controllerInfo) hasDrives() bool {
	return c.kind() == kindMegaRAID && len(c.PhysicalDrives) > 0
}

// health returns the state of the health chart, or "" if the controller did not report its status.
func (c *controllerInfo) health() string {
	healthyStatus := "optimal"
	if c.kind() == kindHBA {
		healthyStatus = "ok"
	}
	switch {
	case c.Status.Controller == nil:
		return ""
	case strings.EqualFold(*c.Status.Controller, healthyStatus):
		return "healthy"
	default:
		return "unhealthy"
	}
}

func (c *controllerInfo) hasROCSensor() bool {
	return strings.EqualFold(c.Hardware.ROCSensor, "present")
}

// rocTemperature returns NaN if the controller did not report it.
func (c *controllerInfo) rocTemperature() float64 {
	temperature := cmp.Or(c.Hardware.ROCTemperature, c.Hardware.ROCTemperatureOld)
	if !c.hasROCSensor() || temperature == nil {
		return math.NaN()
	}
	return float64(*temperature)
}

// bbuState returns the state of the BBU status chart, or "" if the controller did not report a BBU status.
func (c *controllerInfo) bbuState() string {
	if c.Status.BBU == nil {
		return ""
	}
	// https://github.com/prometheus-community/node-exporter-textfile-collector-scripts/issues/27
	switch *c.Status.BBU {
	case "0", "8", "4096": // 0 is optimal, 8 is charging
		return "healthy"
	case "NA", "N/A": // no BBU
		return "na"
	default:
		return "unhealthy"
	}
}
